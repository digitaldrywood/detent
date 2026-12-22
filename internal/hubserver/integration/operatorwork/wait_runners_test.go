package operatorwork_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type waitMCPOutcome struct {
	reply hubfixture.MCPReply
	err   error
}

func decodeRunnerWaitMCPResult(t *testing.T, reply hubfixture.MCPReply) operatortool.RunnerWaitForChangesResult {
	t.Helper()
	raw := hubfixture.MCPData(t, reply, false)
	var out operatortool.RunnerWaitForChangesResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal runner wait_for_changes result: %v (raw=%s)", err, string(raw))
	}
	return out
}

func seedRunnerWaitAdmin(t *testing.T, h *hubfixture.Hosted, name, email, rawToken, role, keyScope string) string {
	t.Helper()
	user := h.User(t, name, role, email, keyScope, "")
	now := h.Now().UTC().Add(-time.Minute)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), user.Identity.Subject)
		if err != nil {
			return err
		}
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: h.Primary,
			ID:             "key_" + rawToken,
			Name:           "Example " + name + " key",
			Hash:           apikey.HashToken(rawToken),
			Scope:          "operator",
			KeyScope:       keyScope,
			ProjectAccess:  "all",
			Kind:           "personal",
			UserID:         member.UserID,
			MembershipID:   member.MembershipID,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	return rawToken
}

type seededWaitRunner struct {
	runnerID     string
	machineID    tracker.MachineID
	credentialID string
}

func seedWaitRunner(t *testing.T, h *hubfixture.Hosted, suffix string, capacity int64, verifiedVersion string) seededWaitRunner {
	t.Helper()
	return seedWaitRunnerWithCredentialExpiry(t, h, suffix, capacity, verifiedVersion, h.Now().UTC().Add(24*time.Hour))
}

func seedWaitRunnerWithCredentialExpiry(t *testing.T, h *hubfixture.Hosted, suffix string, capacity int64, verifiedVersion string, credExpires time.Time) seededWaitRunner {
	t.Helper()
	now := h.Now().UTC()
	expires := now.Add(24 * time.Hour)
	runnerID := "runner_" + suffix
	machineID := tracker.MachineID("machine_" + suffix)
	credID := "cred_" + suffix
	token := "runner_tok_" + suffix
	hash := apikey.HashToken(token)
	operations := []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: h.Primary,
			ID:             credID,
			Name:           "Example runner " + suffix,
			Hash:           hash,
			Fingerprint:    hubapi.TokenFingerprint(hash),
			Scope:          "worker",
			NativeOnly:     true,
			CreatedAt:      now.Add(-time.Minute),
			UpdatedAt:      now.Add(-time.Minute),
			ExpiresAt:      &credExpires,
			ProjectAccess:  "all",
			Kind:           "service",
		}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{
			OrganizationID: h.Primary,
			ID:             "enroll_" + suffix,
			RunnerID:       runnerID,
			MachineID:      machineID,
			TokenHash:      apikey.HashToken("enroll_tok_" + suffix),
			Scope:          "organization",
			Operations:     operations,
			CreatedAt:      now.Add(-time.Minute),
			ExpiresAt:      expires,
			CreatedBy:      "test_admin",
		}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), "enroll_"+suffix, runnerID, machineID, now.Add(-time.Minute)); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{
			OrganizationID: h.Primary,
			ID:             string(machineID),
			Hostname:       "example-host-" + suffix,
			DisplayName:    "Example Host " + suffix,
			Capacity:       capacity,
			Version:        verifiedVersion,
		}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{
			OrganizationID:   h.Primary,
			RunnerID:         runnerID,
			MachineID:        machineID,
			TokenID:          credID,
			EnrollmentID:     "enroll_" + suffix,
			Scope:            "organization",
			State:            "active",
			DisplayName:      "Example Runner " + suffix,
			Operations:       operations,
			CapacityLimit:    capacity,
			ReportedCapacity: capacity,
			OS:               "linux",
			Architecture:     "amd64",
			CreatedAt:        now.Add(-time.Minute),
			ExpiresAt:        expires,
			LastHeartbeatAt:  now,
		}); err != nil {
			return err
		}
		if verifiedVersion != "" {
			if err := w.ReplaceRunnerUpdateObservation(t.Context(), runnerID, makeVerifiedUpdateObservation(verifiedVersion, now)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return seededWaitRunner{runnerID: runnerID, machineID: machineID, credentialID: credID}
}

func makeVerifiedUpdateObservation(version string, at time.Time) *runnerauth.UpdateObservation {
	sha := strings.Repeat("a", 64)
	commit := strings.Repeat("b", 40)
	obs := &runnerauth.UpdateObservation{
		Discovery:  "up_to_date",
		Protocol:   1,
		Service:    "detent",
		Supported:  true,
		ObservedAt: at,
		ReceivedAt: at,
		Running: runnerauth.BuildEvidence{
			Version:         version,
			Commit:          commit,
			Source:          "release",
			SHA256:          sha,
			OS:              "linux",
			Architecture:    "amd64",
			VerifiedRelease: true,
			ObservedAt:      at,
		},
	}
	obs.Revision = obs.BuildRevision()
	return obs
}

func isMCPError(reply hubfixture.MCPReply) bool {
	if reply.Error != nil || len(reply.Result) == 0 {
		return true
	}
	var res struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(reply.Result, &res) == nil && res.IsError
}

func seedRunnerActiveLease(t *testing.T, h *hubfixture.Hosted, runner seededWaitRunner, itemNum int64, leaseID string) leasestore.Lease {
	t.Helper()
	now := h.Now().UTC()
	var lease leasestore.Lease
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		state := "Todo"
		item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          tracker.NativeWorkItemID(fmt.Sprintf("wi_runner_%d", itemNum)),
			Number:            itemNum,
			Revision:          1,
			Title:             fmt.Sprintf("Example item %d", itemNum),
			WorkflowStateName: &state,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return fmt.Errorf("create work item: %w", err)
		}
		lease, err = w.Claim(t.Context(), leasestore.Claim{
			IssueID:          item.ID,
			ExpectedRevision: item.Revision,
			MachineID:        string(runner.machineID),
			RunnerID:         runner.runnerID,
			SessionID:        "session_" + leaseID,
			LeaseID:          leaseID,
			TTL:              10 * time.Minute,
		})
		if err != nil {
			return fmt.Errorf("claim lease: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return lease
}

type testRunnerClock struct {
	mu     sync.Mutex
	now    time.Time
	onRead func(returned time.Time)
}

func newTestRunnerClock() *testRunnerClock {
	return &testRunnerClock{now: time.Now().UTC().Truncate(time.Microsecond)}
}

func (c *testRunnerClock) Now() time.Time {
	c.mu.Lock()
	ret := c.now
	hook := c.onRead
	c.mu.Unlock()
	if hook != nil {
		hook(ret)
	}
	return ret
}

func (c *testRunnerClock) SetOnRead(fn func(returned time.Time)) {
	c.mu.Lock()
	c.onRead = fn
	c.mu.Unlock()
}

func (c *testRunnerClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newHostedRunnerWait(t *testing.T, customize ...func(*hubfixture.Config)) (*hubfixture.Hosted, *testRunnerClock) {
	t.Helper()
	clk := newTestRunnerClock()
	opts := append([]func(*hubfixture.Config){func(cfg *hubfixture.Config) {
		cfg.Clock = clk.Now
	}}, customize...)
	h := hubfixture.NewHostedSecurity(t, opts...)
	return h, clk
}

func TestWaitForRunnerChangesIdleHeartbeatAndLeaseRenewal(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var waitTimers []chan time.Time
	clk := &testRunnerClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Clock = clk.Now
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 25*time.Second {
						ch := make(chan time.Time, 1)
						mu.Lock()
						waitTimers = append(waitTimers, ch)
						mu.Unlock()
						return hubdeps.Timer{C: ch, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					timer := time.NewTimer(dur)
					return hubdeps.Timer{C: timer.C, Reset: func(d time.Duration) { timer.Reset(d) }, Stop: func() { timer.Stop() }}
				},
			},
		})
	})
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-idle-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "idle_1", 4, "0.209.0")
	r2 := seedWaitRunner(t, h, "idle_2", 2, "0.209.0")
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r2.runnerID)
		if err != nil {
			return err
		}
		id.Availability = runnerstore.Availability{
			Timezone:    "UTC",
			Windows:     []string{"Mon-Fri 09:00-17:00"},
			WindowSlots: map[string]int{"Mon-Fri 09:00-17:00": 2},
		}
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}
	lease := seedRunnerActiveLease(t, h, r1, 101, "lease_idle_1")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID, r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatalf("bootstrap wait_for_changes error = %v", err)
	}
	bootstrap := decodeRunnerWaitMCPResult(t, bootstrapReply)
	if bootstrap.Cursor == "" || len(bootstrap.Changes) != 0 {
		t.Fatalf("bootstrap = %+v, want cursor and empty changes", bootstrap)
	}

	waitSec := 25
	waitCh := make(chan waitMCPOutcome, 1)
	go func() {
		reply, callErr := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r1.runnerID, r2.runnerID},
			Cursor:         bootstrap.Cursor,
			TimeoutSeconds: &waitSec,
		})
		waitCh <- waitMCPOutcome{reply: reply, err: callErr}
	}()

	testenv.WaitUntil(t, t.Context(), func() error {
		mu.Lock()
		defer mu.Unlock()
		if len(waitTimers) == 0 {
			return fmt.Errorf("waiting for runner wait timer registration")
		}
		return nil
	})

	for step := 1; step <= 3; step++ {
		clk.Advance(10 * time.Second)
		ts := clk.Now()
		for _, runner := range []seededWaitRunner{r1, r2} {
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				id, err := w.RunnerIdentity(t.Context(), runner.runnerID)
				if err != nil {
					return err
				}
				id.LastHeartbeatAt = ts
				if err := w.UpdateRunnerIdentity(t.Context(), id); err != nil {
					return err
				}
				return w.ReplaceRunnerUpdateObservation(t.Context(), runner.runnerID, makeVerifiedUpdateObservation("0.209.0", ts))
			}); err != nil {
				t.Fatalf("idle heartbeat %d for %s: %v", step, runner.runnerID, err)
			}
		}
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.Renew(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, 10*time.Minute)
			return err
		}); err != nil {
			t.Fatalf("lease renew %d: %v", step, err)
		}
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r2.runnerID)
		if err != nil {
			return err
		}
		id.Tags = []string{"rollout-canary"}
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatalf("tag-only routing edit on windowed runner: %v", err)
	}

	var seqAfterIdle int64
	if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		reader := r.(runnerstore.RunnerChangeReader)
		state, err := reader.RunnerChangeDeliveryState(t.Context(), []viewstore.BoardDeliverySubject{{}}, h.Now().UTC())
		if err != nil {
			return err
		}
		seqAfterIdle = state.Head.Sequence
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seqAfterIdle != bootstrap.Sequence {
		t.Fatalf("runner_change_sequences advanced during idle heartbeats/lease renewals: got %d, want %d", seqAfterIdle, bootstrap.Sequence)
	}

	select {
	case outcome := <-waitCh:
		t.Fatalf("waiter returned early on idle heartbeat traffic: reply=%+v err=%v", outcome.reply, outcome.err)
	default:
	}

	mu.Lock()
	timerCh := waitTimers[0]
	mu.Unlock()
	timerCh <- h.Now().UTC()

	outcome := <-waitCh
	if outcome.err != nil {
		t.Fatalf("waiter error = %v", outcome.err)
	}
	got := decodeRunnerWaitMCPResult(t, outcome.reply)
	if !got.TimedOut || len(got.Changes) != 0 || got.Sequence != bootstrap.Sequence || got.Cursor == "" {
		t.Fatalf("idle timeout result = %+v, want timed_out=true changes=[] sequence=%d", got, bootstrap.Sequence)
	}

	var inHook atomic.Bool
	var hookCount atomic.Int32
	var hookErrMu sync.Mutex
	var hookErr error
	clk.SetOnRead(func(returned time.Time) {
		if !inHook.CompareAndSwap(false, true) {
			return
		}
		defer inHook.Store(false)
		hookCount.Add(1)
		clk.Advance(time.Second)
		ts := clk.Now()
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
			if err != nil {
				return err
			}
			id.LastHeartbeatAt = ts
			return w.UpdateRunnerIdentity(t.Context(), id)
		}); err != nil {
			hookErrMu.Lock()
			if hookErr == nil {
				hookErr = err
			}
			hookErrMu.Unlock()
		}
	})
	defer clk.SetOnRead(nil)

	raceReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID, r2.runnerID},
		Cursor:         got.Cursor,
		TimeoutSeconds: &zero,
	})
	clk.SetOnRead(nil)
	if err != nil {
		t.Fatalf("replay during concurrent heartbeat error = %v", err)
	}
	hookErrMu.Lock()
	hErr := hookErr
	hookErrMu.Unlock()
	if hErr != nil {
		t.Fatalf("concurrent heartbeat commit error = %v", hErr)
	}
	if hookCount.Load() == 0 {
		t.Fatal("expected concurrent heartbeat hook to run during replay")
	}
	raceResult := decodeRunnerWaitMCPResult(t, raceReply)
	if raceResult.ResyncRequired || len(raceResult.Changes) != 0 || raceResult.Sequence != bootstrap.Sequence {
		t.Fatalf("replay with heartbeat committed before snapshot acquisition = %+v, want idle with no changes and sequence=%d", raceResult, bootstrap.Sequence)
	}
}

func TestWaitForRunnerChangesDrainAndReleaseTransition(t *testing.T) {
	t.Parallel()
	h, clk := newHostedRunnerWait(t)
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-drain-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "rollout_1", 4, "0.209.0")
	lease := seedRunnerActiveLease(t, h, r1, 201, "lease_rollout_1")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := decodeRunnerWaitMCPResult(t, bootstrapReply)

	waitSec := 25
	drainCh := make(chan waitMCPOutcome, 1)
	go func() {
		reply, callErr := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r1.runnerID},
			Cursor:         bootstrap.Cursor,
			TimeoutSeconds: &waitSec,
		})
		drainCh <- waitMCPOutcome{reply: reply, err: callErr}
	}()

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.State = "draining"
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}

	drainOutcome := <-drainCh
	if drainOutcome.err != nil {
		t.Fatalf("drain wait error = %v", drainOutcome.err)
	}
	afterDrainState := decodeRunnerWaitMCPResult(t, drainOutcome.reply)
	if len(afterDrainState.Changes) != 1 || afterDrainState.Changes[0].RoutingState != "draining" || afterDrainState.Changes[0].OccupiedSlots != 1 {
		t.Fatalf("afterDrainState = %+v, want 1 change with routing_state=draining occupied_slots=1", afterDrainState)
	}

	clk.Advance(5 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "completed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r1.runnerID, makeVerifiedUpdateObservation("0.210.0", clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}

	replayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         afterDrainState.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	replayed := decodeRunnerWaitMCPResult(t, replayReply)
	if len(replayed.Changes) != 2 {
		t.Fatalf("replayed changes = %+v, want 2 independent changes (drain 1->0 and release 0.210.0)", replayed.Changes)
	}
	if replayed.Changes[0].OccupiedSlots != 0 || replayed.Changes[0].VerifiedRunningRelease != "0.209.0" || !slices.Contains(replayed.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("first change = %+v, want occupied_slots=0 release=0.209.0 changed_fields containing occupied_slots", replayed.Changes[0])
	}
	if replayed.Changes[1].OccupiedSlots != 0 || replayed.Changes[1].VerifiedRunningRelease != "0.210.0" || !slices.Contains(replayed.Changes[1].ChangedFields, "verified_running_release") {
		t.Fatalf("second change = %+v, want occupied_slots=0 release=0.210.0 changed_fields containing verified_running_release", replayed.Changes[1])
	}
	var releaseDeltaOccupied *int
	if err := h.Admin.QueryRowContext(t.Context(),
		`SELECT occupied_slots FROM runner_change_deltas WHERE organization_id=$1 AND sequence=$2`,
		string(h.Primary), replayed.Changes[1].Sequence,
	).Scan(&releaseDeltaOccupied); err != nil {
		t.Fatal(err)
	}
	if releaseDeltaOccupied != nil {
		t.Fatalf("verified_running_release delta occupied_slots = %d, want NULL (INV-18 no write-tx lease recount)", *releaseDeltaOccupied)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.CapacityLimit = 6
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}
	capReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         replayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	capChange := decodeRunnerWaitMCPResult(t, capReply)
	if len(capChange.Changes) != 1 || capChange.Changes[0].ConfiguredSlots != 6 || !slices.Contains(capChange.Changes[0].ChangedFields, "configured_slots") {
		t.Fatalf("configured slots change = %+v, want configured_slots=6", capChange)
	}

	r2 := seedWaitRunner(t, h, "rollout_expiry", 4, "0.209.0")
	_ = seedRunnerActiveLease(t, h, r2, 202, "lease_rollout_expiry")
	r2BootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r2Bootstrap := decodeRunnerWaitMCPResult(t, r2BootstrapReply)
	if r2Bootstrap.Cursor == "" || len(r2Bootstrap.Changes) != 0 || r2Bootstrap.ResyncRequired {
		t.Fatalf("r2 bootstrap = %+v, want cursor and no changes", r2Bootstrap)
	}

	step := runnerauth.HeartbeatTimeout / 2
	for remaining := 11 * time.Minute; remaining > 0; {
		d := min(remaining, step)
		clk.Advance(d)
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			id, err := w.RunnerIdentity(t.Context(), r2.runnerID)
			if err != nil {
				return err
			}
			id.LastHeartbeatAt = clk.Now()
			return w.UpdateRunnerIdentity(t.Context(), id)
		}); err != nil {
			t.Fatal(err)
		}
		remaining -= d
	}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r2.runnerID, makeVerifiedUpdateObservation("0.210.0", clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}

	expiryReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         r2Bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	expiryReplayed := decodeRunnerWaitMCPResult(t, expiryReplayReply)
	if !expiryReplayed.ResyncRequired || expiryReplayed.ResyncReason != "history_gap" || expiryReplayed.Cursor == "" || len(expiryReplayed.Changes) != 0 {
		t.Fatalf("expired lease + release replay = %+v, want resync_required=true reason=history_gap", expiryReplayed)
	}

	afterExpiryResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         expiryReplayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterExpiryResync := decodeRunnerWaitMCPResult(t, afterExpiryResyncReply)
	if afterExpiryResync.ResyncRequired || len(afterExpiryResync.Changes) != 0 {
		t.Fatalf("after expiry resync = %+v, want idle with no changes or resync", afterExpiryResync)
	}

	r3 := seedWaitRunner(t, h, "rollout_explicit_expire", 4, "0.209.0")
	lease3 := seedRunnerActiveLease(t, h, r3, 203, "lease_rollout_explicit_expire")
	r3BootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3Bootstrap := decodeRunnerWaitMCPResult(t, r3BootstrapReply)
	if r3Bootstrap.Cursor == "" || len(r3Bootstrap.Changes) != 0 || r3Bootstrap.ResyncRequired {
		t.Fatalf("r3 bootstrap = %+v, want cursor and no changes", r3Bootstrap)
	}

	for remaining := 11 * time.Minute; remaining > 0; {
		d := min(remaining, step)
		clk.Advance(d)
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			id, err := w.RunnerIdentity(t.Context(), r3.runnerID)
			if err != nil {
				return err
			}
			id.LastHeartbeatAt = clk.Now()
			return w.UpdateRunnerIdentity(t.Context(), id)
		}); err != nil {
			t.Fatal(err)
		}
		remaining -= d
	}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r3.runnerID, makeVerifiedUpdateObservation("0.210.0", clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Expire(t.Context(), leasestore.Fence{LeaseID: lease3.LeaseID, FencingToken: lease3.FencingToken})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	explicitExpireReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         r3Bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	explicitExpireReplayed := decodeRunnerWaitMCPResult(t, explicitExpireReplayReply)
	if explicitExpireReplayed.ResyncRequired {
		if explicitExpireReplayed.ResyncReason != "history_gap" || explicitExpireReplayed.Cursor == "" || len(explicitExpireReplayed.Changes) != 0 {
			t.Fatalf("explicit expire after release replay = %+v, want resync_required=true reason=history_gap with usable cursor", explicitExpireReplayed)
		}
	} else {
		if len(explicitExpireReplayed.Changes) != 2 ||
			explicitExpireReplayed.Changes[0].OccupiedSlots != 0 ||
			explicitExpireReplayed.Changes[0].VerifiedRunningRelease != "0.209.0" ||
			explicitExpireReplayed.Changes[1].OccupiedSlots != 0 ||
			explicitExpireReplayed.Changes[1].VerifiedRunningRelease != "0.210.0" {
			t.Fatalf("explicit expire after release replay = %+v, want drain first then release at 0 slots or history_gap", explicitExpireReplayed)
		}
	}

	afterExplicitExpireReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         explicitExpireReplayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterExplicitExpire := decodeRunnerWaitMCPResult(t, afterExplicitExpireReply)
	if afterExplicitExpire.ResyncRequired || len(afterExplicitExpire.Changes) != 0 {
		t.Fatalf("after explicit expire resync = %+v, want idle with no changes or resync", afterExplicitExpire)
	}
}

func TestWaitForRunnerChangesOfflineAndReconnect(t *testing.T) {
	t.Parallel()
	h, clk := newHostedRunnerWait(t)
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-offline-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "offline_1", 2, "0.210.0")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := decodeRunnerWaitMCPResult(t, bootstrapReply)

	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	offlineReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	offline := decodeRunnerWaitMCPResult(t, offlineReply)
	if len(offline.Changes) != 1 || offline.Changes[0].ConnectionStatus != "offline" || !slices.Contains(offline.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("offline result = %+v, want connection_status=offline", offline)
	}

	waitSec := 25
	reconnectCh := make(chan waitMCPOutcome, 1)
	go func() {
		reply, callErr := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r1.runnerID},
			Cursor:         offline.Cursor,
			TimeoutSeconds: &waitSec,
		})
		reconnectCh <- waitMCPOutcome{reply: reply, err: callErr}
	}()

	clk.Advance(10 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.LastHeartbeatAt = clk.Now()
		return w.UpdateRunnerIdentity(t.Context(), id)
	}); err != nil {
		t.Fatal(err)
	}

	reconnectOutcome := <-reconnectCh
	if reconnectOutcome.err != nil {
		t.Fatalf("reconnect wait error = %v", reconnectOutcome.err)
	}
	reconnected := decodeRunnerWaitMCPResult(t, reconnectOutcome.reply)
	if len(reconnected.Changes) != 1 || reconnected.Changes[0].ConnectionStatus != "online" || !slices.Contains(reconnected.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("reconnected = %+v, want connection_status=online", reconnected)
	}

	fromBeforeReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	fromBefore := decodeRunnerWaitMCPResult(t, fromBeforeReply)
	if len(fromBefore.Changes) != 2 {
		t.Fatalf("resume across offline+reconnect = %+v, want 2 changes (offline then online)", fromBefore)
	}
	if fromBefore.Changes[0].ConnectionStatus != "offline" || !slices.Contains(fromBefore.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("first resume change = %+v, want connection_status=offline", fromBefore.Changes[0])
	}
	if fromBefore.Changes[1].ConnectionStatus != "online" || !slices.Contains(fromBefore.Changes[1].ChangedFields, "connection_status") {
		t.Fatalf("second resume change = %+v, want connection_status=online", fromBefore.Changes[1])
	}
	if fromBefore.Changes[0].Sequence >= fromBefore.Changes[1].Sequence {
		t.Fatalf("resume sequences = %d, %d; want strictly increasing", fromBefore.Changes[0].Sequence, fromBefore.Changes[1].Sequence)
	}

	r2 := seedWaitRunnerWithCredentialExpiry(t, h, "offline_expire_2", 2, "0.210.0", clk.Now().Add(10*time.Minute))
	expireBootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	expireBoot := decodeRunnerWaitMCPResult(t, expireBootReply)

	clk.Advance(11 * time.Minute)
	expiredReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         expireBoot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	expired := decodeRunnerWaitMCPResult(t, expiredReply)
	if !expired.ResyncRequired || expired.ResyncReason != "history_gap" {
		t.Fatalf("offline-then-expired replay = %+v, want resync_required=true resync_reason=history_gap", expired)
	}
	if len(expired.Changes) != 0 {
		t.Fatalf("offline-then-expired changes = %+v, want empty on resync", expired.Changes)
	}
	afterExpireReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         expired.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterExpire := decodeRunnerWaitMCPResult(t, afterExpireReply)
	if afterExpire.ResyncRequired || len(afterExpire.Changes) != 0 {
		t.Fatalf("after offline-then-expired resync = %+v, want idle", afterExpire)
	}

	r3 := seedWaitRunner(t, h, "offline_revoke_3", 2, "0.210.0")
	revokeBootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	revokeBoot := decodeRunnerWaitMCPResult(t, revokeBootReply)

	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RevokeAccessCredential(t.Context(), r3.credentialID, clk.Now())
	}); err != nil {
		t.Fatal(err)
	}

	revokedAfterOfflineReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         revokeBoot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	revokedAfterOffline := decodeRunnerWaitMCPResult(t, revokedAfterOfflineReply)
	if !revokedAfterOffline.ResyncRequired || revokedAfterOffline.ResyncReason != "history_gap" {
		t.Fatalf("offline-then-revoked replay = %+v, want resync_required=true resync_reason=history_gap", revokedAfterOffline)
	}
	if len(revokedAfterOffline.Changes) != 0 {
		t.Fatalf("offline-then-revoked changes = %+v, want empty on resync", revokedAfterOffline.Changes)
	}
	afterRevokeResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         revokedAfterOffline.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterRevokeResync := decodeRunnerWaitMCPResult(t, afterRevokeResyncReply)
	if afterRevokeResync.ResyncRequired || len(afterRevokeResync.Changes) != 0 {
		t.Fatalf("after offline-then-revoked resync = %+v, want idle", afterRevokeResync)
	}

	r4 := seedWaitRunner(t, h, "online_revoke_4", 2, "0.210.0")
	directRevokeBootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	directRevokeBoot := decodeRunnerWaitMCPResult(t, directRevokeBootReply)

	clk.Advance(10 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RevokeAccessCredential(t.Context(), r4.credentialID, clk.Now())
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	directRevokedReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID},
		Cursor:         directRevokeBoot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	directRevoked := decodeRunnerWaitMCPResult(t, directRevokedReply)
	if directRevoked.ResyncRequired || len(directRevoked.Changes) != 1 || directRevoked.Changes[0].ConnectionStatus != "revoked" || !slices.Contains(directRevoked.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("direct online-then-revoked replay = %+v, want single connection_status=revoked change", directRevoked)
	}

	r5 := seedWaitRunner(t, h, "offline_routing_reconnect_5", 2, "0.210.0")
	r5BootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r5.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r5Boot := decodeRunnerWaitMCPResult(t, r5BootReply)

	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r5.runnerID)
		if err != nil {
			return err
		}
		id.State = "draining"
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r5.runnerID)
		if err != nil {
			return err
		}
		id.LastHeartbeatAt = clk.Now()
		return w.UpdateRunnerIdentity(t.Context(), id)
	}); err != nil {
		t.Fatal(err)
	}

	r5ReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r5.runnerID},
		Cursor:         r5Boot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r5Replayed := decodeRunnerWaitMCPResult(t, r5ReplayReply)
	if r5Replayed.ResyncRequired || len(r5Replayed.Changes) != 3 {
		t.Fatalf("offline-routing-reconnect replay = %+v, want 3 ordered changes (offline/active, offline/draining, online/draining)", r5Replayed)
	}
	if r5Replayed.Changes[0].ConnectionStatus != "offline" || r5Replayed.Changes[0].RoutingState != "active" || !slices.Contains(r5Replayed.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("r5 change[0] = %+v, want offline/active", r5Replayed.Changes[0])
	}
	if r5Replayed.Changes[1].ConnectionStatus != "offline" || r5Replayed.Changes[1].RoutingState != "draining" || !slices.Contains(r5Replayed.Changes[1].ChangedFields, "routing_state") {
		t.Fatalf("r5 change[1] = %+v, want offline/draining", r5Replayed.Changes[1])
	}
	if r5Replayed.Changes[2].ConnectionStatus != "online" || r5Replayed.Changes[2].RoutingState != "draining" || !slices.Contains(r5Replayed.Changes[2].ChangedFields, "connection_status") {
		t.Fatalf("r5 change[2] = %+v, want online/draining", r5Replayed.Changes[2])
	}
	if r5Replayed.Changes[0].Sequence >= r5Replayed.Changes[1].Sequence || r5Replayed.Changes[1].Sequence >= r5Replayed.Changes[2].Sequence {
		t.Fatalf("r5 sequences = %d, %d, %d; want strictly increasing", r5Replayed.Changes[0].Sequence, r5Replayed.Changes[1].Sequence, r5Replayed.Changes[2].Sequence)
	}
	r5AfterReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r5.runnerID},
		Cursor:         r5Replayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r5After := decodeRunnerWaitMCPResult(t, r5AfterReply)
	if r5After.ResyncRequired || len(r5After.Changes) != 0 {
		t.Fatalf("after r5 replay = %+v, want idle", r5After)
	}

	r6 := seedWaitRunner(t, h, "offline_release_reconnect_6", 2, "0.210.0")
	r6BootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r6.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r6Boot := decodeRunnerWaitMCPResult(t, r6BootReply)

	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r6.runnerID, makeVerifiedUpdateObservation("0.211.0", clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r6.runnerID)
		if err != nil {
			return err
		}
		id.LastHeartbeatAt = clk.Now()
		return w.UpdateRunnerIdentity(t.Context(), id)
	}); err != nil {
		t.Fatal(err)
	}

	r6ReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r6.runnerID},
		Cursor:         r6Boot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r6Replayed := decodeRunnerWaitMCPResult(t, r6ReplayReply)
	if r6Replayed.ResyncRequired {
		if r6Replayed.ResyncReason != "history_gap" || r6Replayed.Cursor == "" || len(r6Replayed.Changes) != 0 {
			t.Fatalf("offline-release-reconnect replay = %+v, want resync_required=true reason=history_gap with usable cursor", r6Replayed)
		}
	} else {
		if len(r6Replayed.Changes) != 3 ||
			r6Replayed.Changes[0].ConnectionStatus != "offline" || r6Replayed.Changes[0].VerifiedRunningRelease != "0.210.0" || !slices.Contains(r6Replayed.Changes[0].ChangedFields, "connection_status") ||
			r6Replayed.Changes[1].ConnectionStatus != "offline" || r6Replayed.Changes[1].VerifiedRunningRelease != "0.211.0" || !slices.Contains(r6Replayed.Changes[1].ChangedFields, "verified_running_release") ||
			r6Replayed.Changes[2].ConnectionStatus != "online" || r6Replayed.Changes[2].VerifiedRunningRelease != "0.211.0" || !slices.Contains(r6Replayed.Changes[2].ChangedFields, "connection_status") ||
			r6Replayed.Changes[0].Sequence >= r6Replayed.Changes[1].Sequence || r6Replayed.Changes[1].Sequence >= r6Replayed.Changes[2].Sequence {
			t.Fatalf("offline-release-reconnect replay = %+v, want ordered offline/0.210.0 -> offline/0.211.0 -> online/0.211.0 or history_gap", r6Replayed)
		}
	}
	r6AfterReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r6.runnerID},
		Cursor:         r6Replayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r6After := decodeRunnerWaitMCPResult(t, r6AfterReply)
	if r6After.ResyncRequired || len(r6After.Changes) != 0 {
		t.Fatalf("after r6 resync = %+v, want idle", r6After)
	}

	for _, fillerRows := range []int{199, 198} {
		r7 := seedWaitRunner(t, h, fmt.Sprintf("offline_release_page_%d", fillerRows), 2, "0.210.0")
		r7Filler := seedWaitRunner(t, h, fmt.Sprintf("offline_release_filler_%d", fillerRows), 2, "0.210.0")
		r7BootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r7.runnerID, r7Filler.runnerID},
			TimeoutSeconds: &zero,
		})
		if err != nil {
			t.Fatal(err)
		}
		r7Boot := decodeRunnerWaitMCPResult(t, r7BootReply)

		for i := range fillerRows {
			nextCap := int64(3 - (i % 2))
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				id, err := w.RunnerIdentity(t.Context(), r7Filler.runnerID)
				if err != nil {
					return err
				}
				id.CapacityLimit = nextCap
				return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
			}); err != nil {
				t.Fatal(err)
			}
		}

		clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			return w.ReplaceRunnerUpdateObservation(t.Context(), r7.runnerID, makeVerifiedUpdateObservation("0.211.0", clk.Now()))
		}); err != nil {
			t.Fatal(err)
		}
		clk.Advance(10 * time.Second)
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			id, err := w.RunnerIdentity(t.Context(), r7.runnerID)
			if err != nil {
				return err
			}
			id.LastHeartbeatAt = clk.Now()
			return w.UpdateRunnerIdentity(t.Context(), id)
		}); err != nil {
			t.Fatal(err)
		}

		cursor := r7Boot.Cursor
		var r7Changes []operatortool.RunnerChange
		resynced := false
		for page := 0; page < 4; page++ {
			pageReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
				RunnerIDs:      []string{r7.runnerID, r7Filler.runnerID},
				Cursor:         cursor,
				TimeoutSeconds: &zero,
			})
			if err != nil {
				t.Fatal(err)
			}
			pageResult := decodeRunnerWaitMCPResult(t, pageReply)
			if pageResult.ResyncRequired {
				if pageResult.ResyncReason != "history_gap" || pageResult.Cursor == "" || len(pageResult.Changes) != 0 {
					t.Fatalf("filler=%d page=%d resync = %+v, want history_gap with usable cursor and no changes", fillerRows, page, pageResult)
				}
				for _, ch := range r7Changes {
					if ch.VerifiedRunningRelease == "0.211.0" && ch.ConnectionStatus == "online" {
						t.Fatalf("filler=%d emitted stale online release before history_gap: %+v", fillerRows, r7Changes)
					}
				}
				cursor = pageResult.Cursor
				resynced = true
				break
			}
			for _, ch := range pageResult.Changes {
				if ch.RunnerID == r7.runnerID {
					r7Changes = append(r7Changes, ch)
				}
			}
			cursor = pageResult.Cursor
			if !pageResult.HasMore {
				break
			}
		}
		if !resynced {
			if len(r7Changes) != 3 ||
				r7Changes[0].ConnectionStatus != "offline" || r7Changes[0].VerifiedRunningRelease != "0.210.0" || !slices.Contains(r7Changes[0].ChangedFields, "connection_status") ||
				r7Changes[1].ConnectionStatus != "offline" || r7Changes[1].VerifiedRunningRelease != "0.211.0" || !slices.Contains(r7Changes[1].ChangedFields, "verified_running_release") ||
				r7Changes[2].ConnectionStatus != "online" || r7Changes[2].VerifiedRunningRelease != "0.211.0" || !slices.Contains(r7Changes[2].ChangedFields, "connection_status") ||
				r7Changes[0].Sequence >= r7Changes[1].Sequence || r7Changes[1].Sequence >= r7Changes[2].Sequence {
				t.Fatalf("filler=%d r7 cross-page replay = %+v, want ordered offline/0.210.0 -> offline/0.211.0 -> online/0.211.0", fillerRows, r7Changes)
			}
		}
		afterReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r7.runnerID, r7Filler.runnerID},
			Cursor:         cursor,
			TimeoutSeconds: &zero,
		})
		if err != nil {
			t.Fatal(err)
		}
		after := decodeRunnerWaitMCPResult(t, afterReply)
		if after.ResyncRequired || len(after.Changes) != 0 {
			t.Fatalf("filler=%d after cross-page replay = %+v, want idle", fillerRows, after)
		}
	}
}

func TestWaitForRunnerChangesAccessControlAndRevocation(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var waitTimers []chan time.Time
	h, _ := newHostedRunnerWait(t, func(cfg *hubfixture.Config) {
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 25*time.Second {
						ch := make(chan time.Time, 1)
						mu.Lock()
						waitTimers = append(waitTimers, ch)
						mu.Unlock()
						return hubdeps.Timer{C: ch, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					timer := time.NewTimer(dur)
					return hubdeps.Timer{C: timer.C, Reset: func(d time.Duration) { timer.Reset(d) }, Stop: func() { timer.Stop() }}
				},
			},
		})
	})
	adminToken := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-auth-admin", "admin", "admin")
	readToken := seedRunnerWaitAdmin(t, h, "reader", "reader@example.test", "runner-auth-read", "admin", "read")
	viewerToken := seedRunnerWaitAdmin(t, h, "viewer", "viewer@example.test", "runner-auth-viewer", "viewer", "admin")
	r1 := seedWaitRunner(t, h, "auth_1", 2, "0.210.0")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "read key", token: readToken},
		{name: "viewer role", token: viewerToken},
	} {
		reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, tc.token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r1.runnerID},
			TimeoutSeconds: &zero,
		})
		if err != nil {
			t.Fatalf("%s: call error = %v", tc.name, err)
		}
		if !isMCPError(reply) {
			t.Fatalf("%s: expected access refusal, got %+v", tc.name, reply)
		}
	}

	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, adminToken, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := decodeRunnerWaitMCPResult(t, bootstrapReply)

	waitSec := 25
	liveReplyCh := make(chan hubfixture.MCPReply, 1)
	liveErrCh := make(chan error, 1)
	go func() {
		reply, callErr := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, adminToken, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r1.runnerID},
			Cursor:         bootstrap.Cursor,
			TimeoutSeconds: &waitSec,
		})
		if callErr != nil {
			liveErrCh <- callErr
			return
		}
		liveReplyCh <- reply
	}()

	testenv.WaitUntil(t, t.Context(), func() error {
		mu.Lock()
		defer mu.Unlock()
		if len(waitTimers) == 0 {
			return fmt.Errorf("waiting for live runner waiter registration")
		}
		return nil
	})

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RevokeAccessCredential(t.Context(), "key_"+adminToken, h.Now().UTC())
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.State = "draining"
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case callErr := <-liveErrCh:
		t.Fatalf("live revoked wait transport error = %v", callErr)
	case liveReply := <-liveReplyCh:
		if !isMCPError(liveReply) {
			t.Fatalf("live revoked wait succeeded: %+v, want error", liveReply)
		}
	}

	revokedReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, adminToken, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isMCPError(revokedReply) {
		t.Fatalf("revoked key replay succeeded: %+v, want error", revokedReply)
	}
}

func TestWaitForRunnerChangesResyncAfterGapAndExpiry(t *testing.T) {
	t.Parallel()
	h, clk := newHostedRunnerWait(t)
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-gap-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "gap_1", 2, "0.210.0")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0

	missingReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{"runner_does_not_exist"},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isMCPError(missingReply) {
		t.Fatalf("missing runner bootstrap succeeded: %+v, want error", missingReply)
	}

	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := decodeRunnerWaitMCPResult(t, bootstrapReply)

	if _, err := h.Admin.ExecContext(t.Context(),
		`INSERT INTO runner_change_sequences(organization_id,sequence,replay_floor) VALUES($1,$2,$3)
		 ON CONFLICT(organization_id) DO UPDATE SET sequence=$2,replay_floor=$3`,
		string(h.Primary), bootstrap.Sequence+500, bootstrap.Sequence+100,
	); err != nil {
		t.Fatal(err)
	}

	gapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         bootstrap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	gap := decodeRunnerWaitMCPResult(t, gapReply)
	if !gap.ResyncRequired || gap.ResyncReason != "history_gap" || gap.Sequence != bootstrap.Sequence+500 || gap.Cursor == "" || len(gap.Changes) != 0 {
		t.Fatalf("gap result = %+v, want resync_required=true reason=history_gap sequence=%d", gap, bootstrap.Sequence+500)
	}

	clk.Advance(workpage.WaitCursorTTL + time.Minute)
	expiredReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         gap.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	expired := decodeRunnerWaitMCPResult(t, expiredReply)
	if !expired.ResyncRequired || expired.ResyncReason != "cursor_expired" || expired.Cursor == "" || len(expired.Changes) != 0 {
		t.Fatalf("expired result = %+v, want resync_required=true reason=cursor_expired", expired)
	}

	if _, err := h.Admin.ExecContext(t.Context(),
		`INSERT INTO runner_change_sequences(organization_id,sequence,replay_floor) VALUES($1,2060,0)
		 ON CONFLICT(organization_id) DO UPDATE SET sequence=2060,replay_floor=0`,
		string(h.Primary),
	); err != nil {
		t.Fatal(err)
	}
	for seq := int64(1); seq <= 5; seq++ {
		if _, err := h.Admin.ExecContext(t.Context(),
			`INSERT INTO runner_change_deltas(organization_id,sequence,runner_id,connection_status,routing_state,occupied_slots,configured_slots,verified_running_release,changed_fields,occurred_at)
			 VALUES($1,$2,$3,'online','active',0,2,'0.210.0','routing_state',$4)
			 ON CONFLICT(organization_id,sequence) DO NOTHING`,
			string(h.Primary), seq, r1.runnerID, clk.Now(),
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.State = "draining"
		return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
	}); err != nil {
		t.Fatal(err)
	}
	var floorAfterMutation int64
	if err := h.Admin.QueryRowContext(t.Context(), `SELECT replay_floor FROM runner_change_sequences WHERE organization_id=$1`, string(h.Primary)).Scan(&floorAfterMutation); err != nil {
		t.Fatal(err)
	}
	if floorAfterMutation != 0 {
		t.Fatalf("replay_floor after inline runner mutation = %d, want 0 (INV-18 background maintenance only)", floorAfterMutation)
	}
	var trimmedFirst int
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Background, func(w tenantstore.Writer) error {
		var trimErr error
		trimmedFirst, trimErr = w.TrimRunnerChangeDeltas(t.Context(), 512)
		return trimErr
	}); err != nil {
		t.Fatal(err)
	}
	var floorAfterTrim int64
	var remainingOld int
	if err := h.Admin.QueryRowContext(t.Context(), `SELECT replay_floor FROM runner_change_sequences WHERE organization_id=$1`, string(h.Primary)).Scan(&floorAfterTrim); err != nil {
		t.Fatal(err)
	}
	if err := h.Admin.QueryRowContext(t.Context(), `SELECT count(*) FROM runner_change_deltas WHERE organization_id=$1 AND sequence<=5`, string(h.Primary)).Scan(&remainingOld); err != nil {
		t.Fatal(err)
	}
	if trimmedFirst != 5 || floorAfterTrim != 5 || remainingOld != 0 {
		t.Fatalf("after background trim: trimmed=%d replay_floor=%d remaining_old=%d, want 5, 5, 0", trimmedFirst, floorAfterTrim, remainingOld)
	}

	if _, err := h.Admin.ExecContext(t.Context(),
		`INSERT INTO runner_change_sequences(organization_id,sequence,replay_floor) VALUES($1,2200,5)
		 ON CONFLICT(organization_id) DO UPDATE SET sequence=2200,replay_floor=5`,
		string(h.Primary),
	); err != nil {
		t.Fatal(err)
	}
	for seq := int64(6); seq <= 85; seq++ {
		if _, err := h.Admin.ExecContext(t.Context(),
			`INSERT INTO runner_change_deltas(organization_id,sequence,runner_id,routing_state,changed_fields,occurred_at)
			 VALUES($1,$2,$3,'active','routing_state',$4)
			 ON CONFLICT(organization_id,sequence) DO NOTHING`,
			string(h.Primary), seq, r1.runnerID, clk.Now(),
		); err != nil {
			t.Fatal(err)
		}
	}
	const batchLimit = 32
	prevFloor := int64(5)
	batches := 0
	for {
		var deleted int
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Background, func(w tenantstore.Writer) error {
			var trimErr error
			deleted, trimErr = w.TrimRunnerChangeDeltas(t.Context(), batchLimit)
			return trimErr
		}); err != nil {
			t.Fatal(err)
		}
		batches++
		var floor int64
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT replay_floor FROM runner_change_sequences WHERE organization_id=$1`, string(h.Primary)).Scan(&floor); err != nil {
			t.Fatal(err)
		}
		if deleted > 0 && floor <= prevFloor {
			t.Fatalf("batch %d deleted=%d did not advance replay_floor (prev=%d got=%d)", batches, deleted, prevFloor, floor)
		}
		prevFloor = floor
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
			if err != nil {
				return err
			}
			if id.State == "draining" {
				id.State = "active"
			} else {
				id.State = "draining"
			}
			return w.UpdateRunnerRouting(t.Context(), id.Revision, id)
		}); err != nil {
			t.Fatal(err)
		}
		if deleted < batchLimit {
			break
		}
		if batches > 10 {
			t.Fatalf("retention catch-up did not converge after %d batches", batches)
		}
	}
	if batches != 3 || prevFloor != 85 {
		t.Fatalf("retention catch-up batches=%d final replay_floor=%d, want 3 and 85", batches, prevFloor)
	}
	var remainingBacklog int
	if err := h.Admin.QueryRowContext(t.Context(), `SELECT count(*) FROM runner_change_deltas WHERE organization_id=$1 AND sequence<=85`, string(h.Primary)).Scan(&remainingBacklog); err != nil {
		t.Fatal(err)
	}
	if remainingBacklog != 0 {
		t.Fatalf("remaining backlog after catch-up = %d, want 0", remainingBacklog)
	}
}

func TestWaitForRunnerChangesAvailabilityWindowReplay(t *testing.T) {
	t.Parallel()
	clk := &testRunnerClock{now: time.Date(2026, 6, 1, 8, 50, 0, 0, time.UTC)}
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Clock = clk.Now
	})
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-avail-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "avail_1", 2, "0.210.0")
	r2 := seedWaitRunner(t, h, "avail_2", 2, "0.210.0")
	r3 := seedWaitRunner(t, h, "avail_3", 2, "0.210.0")
	r4 := seedWaitRunner(t, h, "avail_4", 2, "0.210.0")
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
		if err != nil {
			return err
		}
		id.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 09:00-09:15"},
		}
		if err := w.UpdateRunnerRouting(t.Context(), id.Revision, id); err != nil {
			return err
		}
		id2, err := w.RunnerIdentity(t.Context(), r2.runnerID)
		if err != nil {
			return err
		}
		id2.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 09:40-10:00"},
		}
		if err := w.UpdateRunnerRouting(t.Context(), id2.Revision, id2); err != nil {
			return err
		}
		id3, err := w.RunnerIdentity(t.Context(), r3.runnerID)
		if err != nil {
			return err
		}
		id3.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 09:00-09:15"},
		}
		if err := w.UpdateRunnerRouting(t.Context(), id3.Revision, id3); err != nil {
			return err
		}
		id4, err := w.RunnerIdentity(t.Context(), r4.runnerID)
		if err != nil {
			return err
		}
		id4.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 09:00-09:15"},
		}
		return w.UpdateRunnerRouting(t.Context(), id4.Revision, id4)
	}); err != nil {
		t.Fatal(err)
	}

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	c0 := decodeRunnerWaitMCPResult(t, bootstrapReply)
	if c0.Cursor == "" || len(c0.Changes) != 0 || c0.ResyncRequired {
		t.Fatalf("bootstrap = %+v, want cursor and no changes", c0)
	}
	r2BootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r2c0 := decodeRunnerWaitMCPResult(t, r2BootstrapReply)
	if r2c0.Cursor == "" || len(r2c0.Changes) != 0 || r2c0.ResyncRequired {
		t.Fatalf("r2 bootstrap = %+v, want cursor and no changes", r2c0)
	}
	r4BootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r4c0 := decodeRunnerWaitMCPResult(t, r4BootstrapReply)
	if r4c0.Cursor == "" || len(r4c0.Changes) != 0 || r4c0.ResyncRequired {
		t.Fatalf("r4 bootstrap = %+v, want cursor and no changes", r4c0)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id2, err := w.RunnerIdentity(t.Context(), r2.runnerID)
		if err != nil {
			return err
		}
		id2.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 09:00-09:05"},
		}
		return w.UpdateRunnerRouting(t.Context(), id2.Revision, id2)
	}); err != nil {
		t.Fatal(err)
	}

	sendIdleHeartbeat := func() {
		t.Helper()
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			for _, runnerID := range []string{r1.runnerID, r2.runnerID, r3.runnerID, r4.runnerID} {
				id, err := w.RunnerIdentity(t.Context(), runnerID)
				if err != nil {
					return err
				}
				id.LastHeartbeatAt = clk.Now()
				if err := w.UpdateRunnerIdentity(t.Context(), id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	advanceOnline := func(total time.Duration) {
		t.Helper()
		step := runnerauth.HeartbeatTimeout / 2
		for remaining := total; remaining > 0; {
			d := min(remaining, step)
			clk.Advance(d)
			sendIdleHeartbeat()
			remaining -= d
		}
	}

	advanceOnline(5 * time.Minute) // 08:55 UTC (still outside_hours)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r4.runnerID, makeVerifiedUpdateObservation("0.211.0", clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}
	beforeWindowReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeWindow := decodeRunnerWaitMCPResult(t, beforeWindowReply)
	if len(beforeWindow.Changes) != 0 || beforeWindow.ResyncRequired {
		t.Fatalf("before window = %+v, want idle with no changes or resync", beforeWindow)
	}

	r3c0855Reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3c0855 := decodeRunnerWaitMCPResult(t, r3c0855Reply)
	if r3c0855.Cursor == "" || len(r3c0855.Changes) != 0 || r3c0855.ResyncRequired {
		t.Fatalf("r3 08:55 bootstrap = %+v, want cursor and no changes", r3c0855)
	}

	advanceOnline(10 * time.Minute) // 09:05 UTC (inside 09:00-09:15 window)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id3, err := w.RunnerIdentity(t.Context(), r3.runnerID)
		if err != nil {
			return err
		}
		id3.State = "draining"
		return w.UpdateRunnerRouting(t.Context(), id3.Revision, id3)
	}); err != nil {
		t.Fatal(err)
	}
	r3DrainReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         r3c0855.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3DrainReplay := decodeRunnerWaitMCPResult(t, r3DrainReplayReply)
	if !r3DrainReplay.ResyncRequired || r3DrainReplay.ResyncReason != "history_gap" || r3DrainReplay.Cursor == "" || len(r3DrainReplay.Changes) != 0 {
		t.Fatalf("r3 opening + draining replay = %+v, want resync_required=true reason=history_gap", r3DrainReplay)
	}
	r3AfterResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         r3DrainReplay.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3AfterResync := decodeRunnerWaitMCPResult(t, r3AfterResyncReply)
	if r3AfterResync.ResyncRequired || len(r3AfterResync.Changes) != 0 {
		t.Fatalf("r3 after resync = %+v, want idle with no changes or resync", r3AfterResync)
	}
	insideWindowReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	c1 := decodeRunnerWaitMCPResult(t, insideWindowReply)
	if c1.ResyncRequired || len(c1.Changes) != 1 || c1.Changes[0].RoutingState != "active" || !slices.Contains(c1.Changes[0].ChangedFields, "routing_state") {
		t.Fatalf("inside window = %+v, want single routing_state=active change", c1)
	}

	advanceOnline(15 * time.Minute) // 09:20 UTC (after 09:15 window close, cursor c0 still within 1h TTL)

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		id4, err := w.RunnerIdentity(t.Context(), r4.runnerID)
		if err != nil {
			return err
		}
		id4.Availability = runnerstore.Availability{
			Timezone: "UTC",
			Windows:  []string{"Mon-Fri 10:00-10:15"},
		}
		return w.UpdateRunnerRouting(t.Context(), id4.Revision, id4)
	}); err != nil {
		t.Fatal(err)
	}
	r4ReleaseThenScheduleReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID},
		Cursor:         r4c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r4ReleaseThenSchedule := decodeRunnerWaitMCPResult(t, r4ReleaseThenScheduleReply)
	if !r4ReleaseThenSchedule.ResyncRequired || r4ReleaseThenSchedule.ResyncReason != "history_gap" || r4ReleaseThenSchedule.Cursor == "" || len(r4ReleaseThenSchedule.Changes) != 0 {
		t.Fatalf("r4 release before window + schedule edit after window = %+v, want resync_required=true reason=history_gap", r4ReleaseThenSchedule)
	}
	r4AfterResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID},
		Cursor:         r4ReleaseThenSchedule.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r4AfterResync := decodeRunnerWaitMCPResult(t, r4AfterResyncReply)
	if r4AfterResync.ResyncRequired || len(r4AfterResync.Changes) != 0 {
		t.Fatalf("r4 after resync = %+v, want idle with no changes or resync", r4AfterResync)
	}

	r2EditedSpanReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         r2c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	r2EditedSpan := decodeRunnerWaitMCPResult(t, r2EditedSpanReply)
	if !r2EditedSpan.ResyncRequired || r2EditedSpan.ResyncReason != "history_gap" || r2EditedSpan.Cursor == "" || len(r2EditedSpan.Changes) != 0 {
		t.Fatalf("r2 edited future schedule replay = %+v, want resync_required=true reason=history_gap", r2EditedSpan)
	}

	fromInsideReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c1.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	fromInside := decodeRunnerWaitMCPResult(t, fromInsideReply)
	if fromInside.ResyncRequired || len(fromInside.Changes) != 1 || fromInside.Changes[0].RoutingState != "outside_hours" || !slices.Contains(fromInside.Changes[0].ChangedFields, "routing_state") {
		t.Fatalf("from inside window = %+v, want single routing_state=outside_hours change", fromInside)
	}

	spanWholeWindowReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	spanned := decodeRunnerWaitMCPResult(t, spanWholeWindowReply)
	if !spanned.ResyncRequired || spanned.ResyncReason != "history_gap" || spanned.Cursor == "" || len(spanned.Changes) != 0 {
		t.Fatalf("cursor spanning full availability window = %+v, want resync_required=true reason=history_gap", spanned)
	}

	clk.Advance(10 * time.Second)
	sendIdleHeartbeat()
	afterResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         spanned.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterResync := decodeRunnerWaitMCPResult(t, afterResyncReply)
	if afterResync.ResyncRequired || len(afterResync.Changes) != 0 {
		t.Fatalf("after resync idle = %+v, want idle with no changes or resync", afterResync)
	}
}

func TestWaitForRunnerChangesExpiredLandingLeaseRenewal(t *testing.T) {
	t.Parallel()
	h, clk := newHostedRunnerWait(t)
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-expired-renew-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "expired_renew_1", 2, "0.210.0")
	lease := seedRunnerActiveLease(t, h, r1, 301, "lease_expired_renew_1")

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	c0 := decodeRunnerWaitMCPResult(t, bootstrapReply)

	advanceOnline := func(total time.Duration) {
		t.Helper()
		step := runnerauth.HeartbeatTimeout / 2
		for remaining := total; remaining > 0; {
			d := min(remaining, step)
			clk.Advance(d)
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				id, err := w.RunnerIdentity(t.Context(), r1.runnerID)
				if err != nil {
					return err
				}
				id.LastHeartbeatAt = clk.Now()
				return w.UpdateRunnerIdentity(t.Context(), id)
			}); err != nil {
				t.Fatal(err)
			}
			remaining -= d
		}
	}

	advanceOnline(2 * time.Minute)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Renew(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, 10*time.Minute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ordinaryReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordinary := decodeRunnerWaitMCPResult(t, ordinaryReply)
	if ordinary.ResyncRequired || len(ordinary.Changes) != 0 || ordinary.Sequence != c0.Sequence {
		t.Fatalf("ordinary renewal = %+v, want idle at sequence %d", ordinary, c0.Sequence)
	}

	advanceOnline(12 * time.Minute) // lease expired, unreleased

	expiredReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cExpired := decodeRunnerWaitMCPResult(t, expiredReply)
	if len(cExpired.Changes) != 1 || cExpired.Changes[0].OccupiedSlots != 0 || !slices.Contains(cExpired.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("expired observation = %+v, want occupied_slots=0", cExpired)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RenewWithLandingCapacity(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, 10*time.Minute, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	spanningReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	spanning := decodeRunnerWaitMCPResult(t, spanningReply)
	if !spanning.ResyncRequired || spanning.ResyncReason != "history_gap" || spanning.Cursor == "" || len(spanning.Changes) != 0 {
		t.Fatalf("spanning expired+renew = %+v, want resync_required=true reason=history_gap", spanning)
	}
	afterSpanningReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         spanning.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterSpanning := decodeRunnerWaitMCPResult(t, afterSpanningReply)
	if afterSpanning.ResyncRequired || len(afterSpanning.Changes) != 0 {
		t.Fatalf("after spanning resync = %+v, want idle", afterSpanning)
	}

	fromExpiredReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         cExpired.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	fromExpired := decodeRunnerWaitMCPResult(t, fromExpiredReply)
	if len(fromExpired.Changes) != 1 || fromExpired.Changes[0].OccupiedSlots != 1 || !slices.Contains(fromExpired.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("from expired cursor = %+v, want single occupied_slots=1 change", fromExpired)
	}

	advanceOnline(12 * time.Minute)
	_ = seedRunnerActiveLease(t, h, r1, 302, "lease_expired_claim_2")

	claimAfterExpiryReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         fromExpired.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimAfterExpiry := decodeRunnerWaitMCPResult(t, claimAfterExpiryReply)
	if !claimAfterExpiry.ResyncRequired || claimAfterExpiry.ResyncReason != "history_gap" || claimAfterExpiry.Cursor == "" || len(claimAfterExpiry.Changes) != 0 {
		t.Fatalf("claim different item after lease expiry = %+v, want resync_required=true reason=history_gap", claimAfterExpiry)
	}
	afterClaimResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         claimAfterExpiry.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterClaimResync := decodeRunnerWaitMCPResult(t, afterClaimResyncReply)
	if afterClaimResync.ResyncRequired || len(afterClaimResync.Changes) != 0 {
		t.Fatalf("after expiry+claim resync = %+v, want idle", afterClaimResync)
	}

	r2 := seedWaitRunner(t, h, "expired_two_slots", 4, "0.210.0")
	_ = seedRunnerActiveLease(t, h, r2, 303, "lease_expired_two_1")
	advanceRunnerOnline := func(runnerID string, total time.Duration) {
		t.Helper()
		step := runnerauth.HeartbeatTimeout / 2
		for remaining := total; remaining > 0; {
			d := min(remaining, step)
			clk.Advance(d)
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				id, err := w.RunnerIdentity(t.Context(), runnerID)
				if err != nil {
					return err
				}
				id.LastHeartbeatAt = clk.Now()
				return w.UpdateRunnerIdentity(t.Context(), id)
			}); err != nil {
				t.Fatal(err)
			}
			remaining -= d
		}
	}
	advanceRunnerOnline(r2.runnerID, 2*time.Minute)
	_ = seedRunnerActiveLease(t, h, r2, 304, "lease_expired_two_2")

	twoSlotsBootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cTwo := decodeRunnerWaitMCPResult(t, twoSlotsBootstrapReply)
	if cTwo.Cursor == "" || len(cTwo.Changes) != 0 || cTwo.ResyncRequired {
		t.Fatalf("two-slot bootstrap = %+v, want cursor and no changes", cTwo)
	}

	advanceRunnerOnline(r2.runnerID, 11*time.Minute)

	twoSlotsReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         cTwo.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	twoSlotsReplayed := decodeRunnerWaitMCPResult(t, twoSlotsReplayReply)
	if !twoSlotsReplayed.ResyncRequired || twoSlotsReplayed.ResyncReason != "history_gap" || twoSlotsReplayed.Cursor == "" || len(twoSlotsReplayed.Changes) != 0 {
		t.Fatalf("two staggered lease expiries replay = %+v, want resync_required=true reason=history_gap", twoSlotsReplayed)
	}

	afterTwoResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         twoSlotsReplayed.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterTwoResync := decodeRunnerWaitMCPResult(t, afterTwoResyncReply)
	if afterTwoResync.ResyncRequired || len(afterTwoResync.Changes) != 0 {
		t.Fatalf("after two-slot expiry resync = %+v, want idle with no changes or resync", afterTwoResync)
	}

	r3 := seedWaitRunner(t, h, "expired_zero_claim", 2, "0.210.0")
	zeroSlotBootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cZero := decodeRunnerWaitMCPResult(t, zeroSlotBootstrapReply)
	if cZero.Cursor == "" || len(cZero.Changes) != 0 || cZero.ResyncRequired {
		t.Fatalf("zero-slot bootstrap = %+v, want cursor and no changes", cZero)
	}

	_ = seedRunnerActiveLease(t, h, r3, 305, "lease_expired_zero_claim_1")
	advanceRunnerOnline(r3.runnerID, 12*time.Minute)

	zeroClaimExpiryReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         cZero.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	zeroClaimExpiry := decodeRunnerWaitMCPResult(t, zeroClaimExpiryReply)
	if !zeroClaimExpiry.ResyncRequired || zeroClaimExpiry.ResyncReason != "history_gap" || zeroClaimExpiry.Cursor == "" || len(zeroClaimExpiry.Changes) != 0 {
		t.Fatalf("zero-slot claim+expiry replay = %+v, want resync_required=true reason=history_gap", zeroClaimExpiry)
	}

	afterZeroClaimResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         zeroClaimExpiry.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterZeroClaimResync := decodeRunnerWaitMCPResult(t, afterZeroClaimResyncReply)
	if afterZeroClaimResync.ResyncRequired || len(afterZeroClaimResync.Changes) != 0 {
		t.Fatalf("after zero-slot claim+expiry resync = %+v, want idle with no changes or resync", afterZeroClaimResync)
	}

	r4 := seedWaitRunner(t, h, "expired_page_release", 2, "0.210.0")
	r4Lease := seedRunnerActiveLease(t, h, r4, 306, "lease_expired_page_release_1")
	filler := seedWaitRunner(t, h, "expired_page_filler", 2, "0.210.0")

	pageBootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID, filler.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cPage := decodeRunnerWaitMCPResult(t, pageBootstrapReply)
	if cPage.Cursor == "" || len(cPage.Changes) != 0 || cPage.ResyncRequired {
		t.Fatalf("page-boundary bootstrap = %+v, want cursor and no changes", cPage)
	}

	advanceRunnersOnline := func(ids []string, total time.Duration) {
		t.Helper()
		step := runnerauth.HeartbeatTimeout / 2
		for remaining := total; remaining > 0; {
			d := min(remaining, step)
			clk.Advance(d)
			for _, id := range ids {
				if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					rec, err := w.RunnerIdentity(t.Context(), id)
					if err != nil {
						return err
					}
					rec.LastHeartbeatAt = clk.Now()
					return w.UpdateRunnerIdentity(t.Context(), rec)
				}); err != nil {
					t.Fatal(err)
				}
			}
			remaining -= d
		}
	}

	advanceRunnersOnline([]string{r4.runnerID, filler.runnerID}, 12*time.Minute)

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		for i := range 199 {
			ver := fmt.Sprintf("0.210.%d", i+1)
			if err := w.ReplaceRunnerUpdateObservation(t.Context(), filler.runnerID, makeVerifiedUpdateObservation(ver, clk.Now())); err != nil {
				return fmt.Errorf("filler update %d: %w", i, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r4.runnerID, makeVerifiedUpdateObservation("0.211.0", clk.Now()))
	}); err != nil {
		t.Fatalf("r4 release update at row 200: %v", err)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RenewWithLandingCapacity(t.Context(), leasestore.Fence{LeaseID: r4Lease.LeaseID, FencingToken: r4Lease.FencingToken}, 10*time.Minute, 1)
		return err
	}); err != nil {
		t.Fatalf("r4 lease revival at row 201: %v", err)
	}

	page1Reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r4.runnerID, filler.runnerID},
		Cursor:         cPage.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	page1 := decodeRunnerWaitMCPResult(t, page1Reply)
	if page1.ResyncRequired {
		if page1.ResyncReason != "history_gap" || page1.Cursor == "" || len(page1.Changes) != 0 {
			t.Fatalf("page1 resync = %+v, want history_gap with usable cursor and no changes", page1)
		}
		afterPageResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r4.runnerID, filler.runnerID},
			Cursor:         page1.Cursor,
			TimeoutSeconds: &zero,
		})
		if err != nil {
			t.Fatal(err)
		}
		afterPageResync := decodeRunnerWaitMCPResult(t, afterPageResyncReply)
		if afterPageResync.ResyncRequired || len(afterPageResync.Changes) != 0 {
			t.Fatalf("after page1 resync = %+v, want idle", afterPageResync)
		}
	} else {
		var r4Changes []operatortool.RunnerChange
		for _, ch := range page1.Changes {
			if ch.RunnerID == r4.runnerID {
				r4Changes = append(r4Changes, ch)
			}
		}
		if len(r4Changes) == 0 {
			t.Fatalf("page1 emitted no changes for %s and did not resync: %+v", r4.runnerID, page1)
		}
		for _, ch := range r4Changes {
			if ch.VerifiedRunningRelease == "0.211.0" && ch.OccupiedSlots != 0 {
				t.Fatalf("page1 emitted release 0.211.0 with inaccurate occupied_slots=%d (want 0 or history_gap before emission): %+v", ch.OccupiedSlots, r4Changes)
			}
		}
	}
}

func TestWaitForRunnerChangesZeroCapacityLandingBatchGrouping(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var waitTimers []chan time.Time
	h, clk := newHostedRunnerWait(t, func(cfg *hubfixture.Config) {
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 25*time.Second {
						ch := make(chan time.Time, 1)
						mu.Lock()
						waitTimers = append(waitTimers, ch)
						mu.Unlock()
						return hubdeps.Timer{C: ch, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					timer := time.NewTimer(dur)
					return hubdeps.Timer{C: timer.C, Reset: func(d time.Duration) { timer.Reset(d) }, Stop: func() { timer.Stop() }}
				},
			},
		})
	})
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, ch := range waitTimers {
			select {
			case ch <- h.Now().UTC():
			default:
			}
		}
	})
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-landing-group-admin", "admin", "admin")
	r1 := seedWaitRunner(t, h, "landing_group_1", 4, "0.210.0")
	now := h.Now().UTC()

	policyID := "policy_native_landing_group"
	digest := strings.Repeat("c", 64)
	blobKey := "orgs/" + string(h.Primary) + "/blobs/sha256/cc/" + digest
	if _, err := h.Admin.ExecContext(t.Context(),
		`INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank)
		 VALUES($1,$2,'Merging',false,true,false,99)
		 ON CONFLICT(organization_id,project_id,name) DO NOTHING`,
		string(h.Primary), string(h.Project),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Admin.ExecContext(t.Context(),
		`INSERT INTO policy_revisions(organization_id,project_id,policy_id,gate_github_pull_request,approved_by,approved_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		 VALUES($1,$2,$3,false,'test_admin',$4,$5,$6,1,1)`,
		string(h.Primary), string(h.Project), policyID, now, blobKey, digest,
	); err != nil {
		t.Fatal(err)
	}

	seedMergingLandingLease := func(itemNum int64, leaseID, sessionID string) leasestore.Lease {
		t.Helper()
		nativeID := tracker.NativeWorkItemID(fmt.Sprintf("wi_landing_group_%d", itemNum))
		var lease leasestore.Lease
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			state := "Merging"
			item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
				OrganizationID:    h.Primary,
				ProjectID:         h.Project,
				NativeID:          nativeID,
				Number:            itemNum,
				Revision:          1,
				Title:             fmt.Sprintf("Example landing item %d", itemNum),
				WorkflowStateName: &state,
				CreatedAt:         now,
				UpdatedAt:         now,
				LastActivityAt:    now,
			})
			if err != nil {
				return err
			}
			lease, err = w.Claim(t.Context(), leasestore.Claim{
				IssueID:          item.ID,
				ExpectedRevision: item.Revision,
				MachineID:        string(r1.machineID),
				RunnerID:         r1.runnerID,
				SessionID:        sessionID,
				LeaseID:          leaseID,
				TTL:              10 * time.Minute,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		changeID := fmt.Sprintf("chg_landing_group_%d", itemNum)
		versionID := fmt.Sprintf("ver_landing_group_%d", itemNum)
		if _, err := h.Admin.ExecContext(t.Context(),
			`WITH chg AS (
			  INSERT INTO change_requests(organization_id,project_id,work_item_id,id,title,current_version_id,created_at,updated_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			  VALUES($1,$2,$3,$4,'Example landing change',$5,$6,$6,$7,$8,1,1)
			  RETURNING organization_id,project_id,id
			)
			INSERT INTO change_versions(organization_id,id,change_id,project_id,number,head_sha,base_sha,merge_base_sha,repository,policy_revision_id,actor_kind,actor_principal_id,external_provider,external_id,external_url,created_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT chg.organization_id,$5,chg.id,chg.project_id,1,$9,$9,$9,'owner/repository',$10,'runner',$11,'','','',$6,$7,$8,1,1 FROM chg`,
			string(h.Primary), string(h.Project), string(nativeID), changeID, versionID, now, blobKey, digest, strings.Repeat("d", 40), policyID, r1.runnerID,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Admin.ExecContext(t.Context(),
			`INSERT INTO change_issue_links(organization_id,project_id,work_item_id,change_id,created_at)
			 VALUES($1,$2,$3,$4,$5)`,
			string(h.Primary), string(h.Project), string(nativeID), changeID, now,
		); err != nil {
			t.Fatal(err)
		}
		return lease
	}

	lease1 := seedMergingLandingLease(401, "lease_landing_group_1", "landing/batch-1/a")
	lease2 := seedMergingLandingLease(402, "lease_landing_group_2", "landing/batch-1/b")

	var waitOccupied int
	if err := h.Repository.ReadTenantSnapshot(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(runnerstore.RunnerChangeReader)
		if !ok {
			return fmt.Errorf("missing RunnerChangeReader")
		}
		recs, err := reader.RunnerWaitRecords(t.Context(), []string{r1.runnerID}, now)
		if err != nil {
			return err
		}
		if len(recs) != 1 {
			return fmt.Errorf("records = %d, want 1", len(recs))
		}
		obs, _ := recs[0].Observe(now)
		waitOccupied = obs.OccupiedSlots
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if waitOccupied != 1 {
		t.Fatalf("grouped zero-capacity landing occupied_slots = %d, want 1", waitOccupied)
	}

	mcpPath := hubfixture.MCPPath(h.Primary)
	zero := 0
	bootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	c0 := decodeRunnerWaitMCPResult(t, bootstrapReply)

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: lease1.LeaseID, FencingToken: lease1.FencingToken}, "completed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	afterFirstReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         c0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterFirst := decodeRunnerWaitMCPResult(t, afterFirstReply)
	if afterFirst.ResyncRequired || len(afterFirst.Changes) != 0 {
		t.Fatalf("after releasing first grouped landing lease = %+v, want no spurious change", afterFirst)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: lease2.LeaseID, FencingToken: lease2.FencingToken}, "completed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	afterFinalReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         afterFirst.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterFinal := decodeRunnerWaitMCPResult(t, afterFinalReply)
	if len(afterFinal.Changes) != 1 || afterFinal.Changes[0].OccupiedSlots != 0 || !slices.Contains(afterFinal.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("after releasing final grouped landing lease = %+v, want single occupied_slots=0 drain", afterFinal)
	}

	var batchItem2 corestore.WorkItem
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		state := "Todo"
		item1, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_reclaim_group_403",
			Number:            403,
			Revision:          1,
			Title:             "Example reclaim group item 403",
			WorkflowStateName: &state,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return err
		}
		if _, err := w.Claim(t.Context(), leasestore.Claim{
			IssueID:          item1.ID,
			ExpectedRevision: item1.Revision,
			MachineID:        string(r1.machineID),
			RunnerID:         r1.runnerID,
			SessionID:        "landing/batch-2/a",
			LeaseID:          "lease_reclaim_group_1",
			LandingCapacity:  1,
			TTL:              10 * time.Minute,
		}); err != nil {
			return err
		}
		batchItem2, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_reclaim_group_404",
			Number:            404,
			Revision:          1,
			Title:             "Example reclaim group item 404",
			WorkflowStateName: &state,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return err
		}
		_, err = w.Claim(t.Context(), leasestore.Claim{
			IssueID:          batchItem2.ID,
			ExpectedRevision: batchItem2.Revision,
			MachineID:        string(r1.machineID),
			RunnerID:         r1.runnerID,
			SessionID:        "landing/batch-2/b",
			LeaseID:          "lease_reclaim_group_2",
			LandingCapacity:  0,
			TTL:              10 * time.Minute,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	reclaimBootstrapReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cReclaim := decodeRunnerWaitMCPResult(t, reclaimBootstrapReply)

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Claim(t.Context(), leasestore.Claim{
			IssueID:          batchItem2.ID,
			ExpectedRevision: batchItem2.Revision,
			MachineID:        string(r1.machineID),
			RunnerID:         r1.runnerID,
			SessionID:        "landing/batch-2/b",
			LeaseID:          "lease_reclaim_group_2_reclaim",
			LandingCapacity:  1,
			TTL:              10 * time.Minute,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	seedRunnerActiveLease(t, h, r1, 405, "lease_reclaim_ordinary_3")

	reclaimReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r1.runnerID},
		Cursor:         cReclaim.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	reclaimReplay := decodeRunnerWaitMCPResult(t, reclaimReplayReply)
	if !reclaimReplay.ResyncRequired || reclaimReplay.ResyncReason != "history_gap" || reclaimReplay.Cursor == "" || len(reclaimReplay.Changes) != 0 {
		t.Fatalf("replay after reclaim grouping + ordinary claim = %+v, want resync_required=true reason=history_gap", reclaimReplay)
	}

	r2 := seedWaitRunner(t, h, "landing_group_link_2", 4, "0.210.0")
	var linkItem1, linkItem2 corestore.WorkItem
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		merging := "Merging"
		var err error
		linkItem1, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_link_group_406",
			Number:            406,
			Revision:          1,
			Title:             "Example link group item 406",
			WorkflowStateName: &merging,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return err
		}
		if _, err := w.Claim(t.Context(), leasestore.Claim{
			IssueID:          linkItem1.ID,
			ExpectedRevision: linkItem1.Revision,
			MachineID:        string(r2.machineID),
			RunnerID:         r2.runnerID,
			SessionID:        "landing/batch-link/a",
			LeaseID:          "lease_link_group_1",
			TTL:              10 * time.Minute,
		}); err != nil {
			return err
		}
		linkItem2, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_link_group_407",
			Number:            407,
			Revision:          1,
			Title:             "Example link group item 407",
			WorkflowStateName: &merging,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return err
		}
		_, err = w.Claim(t.Context(), leasestore.Claim{
			IssueID:          linkItem2.ID,
			ExpectedRevision: linkItem2.Revision,
			MachineID:        string(r2.machineID),
			RunnerID:         r2.runnerID,
			SessionID:        "landing/batch-link/b",
			LeaseID:          "lease_link_group_2",
			TTL:              10 * time.Minute,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seedChange := func(changeID, versionID string, workItemID tracker.NativeWorkItemID) {
		t.Helper()
		if _, err := h.Admin.ExecContext(t.Context(),
			`WITH chg AS (
			  INSERT INTO change_requests(organization_id,project_id,work_item_id,id,title,current_version_id,created_at,updated_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			  VALUES($1,$2,$3,$4,'Example link change',$5,$6,$6,$7,$8,1,1)
			  RETURNING organization_id,project_id,id
			)
			INSERT INTO change_versions(organization_id,id,change_id,project_id,number,head_sha,base_sha,merge_base_sha,repository,policy_revision_id,actor_kind,actor_principal_id,external_provider,external_id,external_url,created_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT chg.organization_id,$5,chg.id,chg.project_id,1,$9,$9,$9,'owner/repository',$10,'runner',$11,'','','',$6,$7,$8,1,1 FROM chg`,
			string(h.Primary), string(h.Project), string(workItemID), changeID, versionID, now, blobKey, digest, strings.Repeat("e", 40), policyID, r2.runnerID,
		); err != nil {
			t.Fatal(err)
		}
	}
	seedChange("chg_link_group_406", "ver_link_group_406", linkItem1.NativeID)
	seedChange("chg_link_group_407", "ver_link_group_407", linkItem2.NativeID)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.LinkIssue(t.Context(), eventstore.Link{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     linkItem1.NativeID,
			ChangeID:       "chg_link_group_406",
		})
	}); err != nil {
		t.Fatal(err)
	}

	linkBootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cLink0 := decodeRunnerWaitMCPResult(t, linkBootReply)

	waitSec := 25
	linkWaitCh := make(chan waitMCPOutcome, 1)
	go func() {
		reply, callErr := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r2.runnerID},
			Cursor:         cLink0.Cursor,
			TimeoutSeconds: &waitSec,
		})
		linkWaitCh <- waitMCPOutcome{reply: reply, err: callErr}
	}()
	testenv.WaitUntil(t, t.Context(), func() error {
		mu.Lock()
		defer mu.Unlock()
		if len(waitTimers) == 0 {
			return fmt.Errorf("waiting for active runner watch registration before LinkIssue")
		}
		return nil
	})

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.LinkIssue(t.Context(), eventstore.Link{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     linkItem2.NativeID,
			ChangeID:       "chg_link_group_407",
		})
	}); err != nil {
		t.Fatal(err)
	}
	afterLinkOutcome := <-linkWaitCh
	if afterLinkOutcome.err != nil {
		t.Fatalf("active watch wait error after LinkIssue = %v", afterLinkOutcome.err)
	}
	afterLink := decodeRunnerWaitMCPResult(t, afterLinkOutcome.reply)
	if afterLink.ResyncRequired || len(afterLink.Changes) != 1 || afterLink.Changes[0].OccupiedSlots != 1 || !slices.Contains(afterLink.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("after linking second grouped Change during active watch = %+v, want occupied_slots=1", afterLink)
	}

	seedRunnerActiveLease(t, h, r2, 408, "lease_link_ordinary_3")

	linkThenClaimReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         cLink0.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	linkThenClaim := decodeRunnerWaitMCPResult(t, linkThenClaimReplayReply)
	if !linkThenClaim.ResyncRequired || linkThenClaim.ResyncReason != "history_gap" || linkThenClaim.Cursor == "" || len(linkThenClaim.Changes) != 0 {
		t.Fatalf("replay across Change link (2->1) + ordinary claim (1->2) = %+v, want resync_required=true reason=history_gap", linkThenClaim)
	}
	afterLinkResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         linkThenClaim.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterLinkResync := decodeRunnerWaitMCPResult(t, afterLinkResyncReply)
	if afterLinkResync.ResyncRequired || len(afterLinkResync.Changes) != 0 {
		t.Fatalf("after Change-link resync = %+v, want idle", afterLinkResync)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		cur, err := w.WorkItem(t.Context(), h.Project, linkItem2.NativeID)
		if err != nil {
			return err
		}
		todo := "Todo"
		cur.WorkflowStateName = &todo
		_, err = w.UpdateWorkItem(t.Context(), cur)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	afterLaneReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r2.runnerID},
		Cursor:         afterLinkResync.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterLane := decodeRunnerWaitMCPResult(t, afterLaneReply)
	if afterLane.ResyncRequired || len(afterLane.Changes) != 1 || afterLane.Changes[0].OccupiedSlots != 3 || !slices.Contains(afterLane.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("after moving grouped Merging item to Todo = %+v, want occupied_slots=3", afterLane)
	}

	r3 := seedWaitRunner(t, h, "landing_group_expire_3", 4, "0.210.0")
	r3Now := clk.Now().UTC()
	var expItem1, expItem2 corestore.WorkItem
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		todo := "Todo"
		ordItem, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_expire_split_ord_409",
			Number:            409,
			Revision:          1,
			Title:             "Example ordinary lease item 409",
			WorkflowStateName: &todo,
			CreatedAt:         r3Now,
			UpdatedAt:         r3Now,
			LastActivityAt:    r3Now,
		})
		if err != nil {
			return err
		}
		if _, err := w.Claim(t.Context(), leasestore.Claim{
			IssueID:          ordItem.ID,
			ExpectedRevision: ordItem.Revision,
			MachineID:        string(r3.machineID),
			RunnerID:         r3.runnerID,
			SessionID:        "sess-expire-split-ord",
			LeaseID:          "lease_expire_split_ord",
			TTL:              2 * time.Minute,
		}); err != nil {
			return err
		}

		merging := "Merging"
		expItem1, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_expire_split_land_410",
			Number:            410,
			Revision:          1,
			Title:             "Example landing group item 410",
			WorkflowStateName: &merging,
			CreatedAt:         r3Now,
			UpdatedAt:         r3Now,
			LastActivityAt:    r3Now,
		})
		if err != nil {
			return err
		}
		if _, err := w.Claim(t.Context(), leasestore.Claim{
			IssueID:          expItem1.ID,
			ExpectedRevision: expItem1.Revision,
			MachineID:        string(r3.machineID),
			RunnerID:         r3.runnerID,
			SessionID:        "landing/batch-expire/a",
			LeaseID:          "lease_expire_split_land_1",
			TTL:              10 * time.Minute,
		}); err != nil {
			return err
		}

		expItem2, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          "wi_expire_split_land_411",
			Number:            411,
			Revision:          1,
			Title:             "Example landing group item 411",
			WorkflowStateName: &merging,
			CreatedAt:         r3Now,
			UpdatedAt:         r3Now,
			LastActivityAt:    r3Now,
		})
		if err != nil {
			return err
		}
		_, err = w.Claim(t.Context(), leasestore.Claim{
			IssueID:          expItem2.ID,
			ExpectedRevision: expItem2.Revision,
			MachineID:        string(r3.machineID),
			RunnerID:         r3.runnerID,
			SessionID:        "landing/batch-expire/b",
			LeaseID:          "lease_expire_split_land_2",
			TTL:              10 * time.Minute,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seedChange("chg_expire_split_410", "ver_expire_split_410", expItem1.NativeID)
	seedChange("chg_expire_split_411", "ver_expire_split_411", expItem2.NativeID)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LinkIssue(t.Context(), eventstore.Link{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     expItem1.NativeID,
			ChangeID:       "chg_expire_split_410",
		}); err != nil {
			return err
		}
		return w.LinkIssue(t.Context(), eventstore.Link{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     expItem2.NativeID,
			ChangeID:       "chg_expire_split_411",
		})
	}); err != nil {
		t.Fatal(err)
	}

	readOccupied := func(runnerID string) int {
		t.Helper()
		var occupied int
		at := clk.Now().UTC()
		if err := h.Repository.ReadTenantSnapshot(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
			reader, ok := r.(runnerstore.RunnerChangeReader)
			if !ok {
				return fmt.Errorf("missing RunnerChangeReader")
			}
			recs, err := reader.RunnerWaitRecords(t.Context(), []string{runnerID}, at)
			if err != nil {
				return err
			}
			if len(recs) != 1 {
				return fmt.Errorf("records = %d, want 1", len(recs))
			}
			obs, _ := recs[0].Observe(at)
			occupied = obs.OccupiedSlots
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return occupied
	}
	if got := readOccupied(r3.runnerID); got != 2 {
		t.Fatalf("initial r3 occupied_slots = %d, want 2", got)
	}

	expireSplitBootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cExpireSplit := decodeRunnerWaitMCPResult(t, expireSplitBootReply)

	step := runnerauth.HeartbeatTimeout / 2
	for remaining := 3 * time.Minute; remaining > 0; {
		d := min(remaining, step)
		clk.Advance(d)
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.RunnerIdentity(t.Context(), r3.runnerID)
			if err != nil {
				return err
			}
			rec.LastHeartbeatAt = clk.Now().UTC()
			return w.UpdateRunnerIdentity(t.Context(), rec)
		}); err != nil {
			t.Fatal(err)
		}
		remaining -= d
	}
	if got := readOccupied(r3.runnerID); got != 1 {
		t.Fatalf("after ordinary lease expiry r3 occupied_slots = %d, want 1", got)
	}

	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		cur, err := w.WorkItem(t.Context(), h.Project, expItem2.NativeID)
		if err != nil {
			return err
		}
		todo := "Todo"
		cur.WorkflowStateName = &todo
		_, err = w.UpdateWorkItem(t.Context(), cur)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := readOccupied(r3.runnerID); got != 2 {
		t.Fatalf("after splitting landing group r3 occupied_slots = %d, want 2", got)
	}

	expireSplitReplayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r3.runnerID},
		Cursor:         cExpireSplit.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	expireSplitReplay := decodeRunnerWaitMCPResult(t, expireSplitReplayReply)
	if expireSplitReplay.ResyncRequired {
		if expireSplitReplay.ResyncReason != "history_gap" || expireSplitReplay.Cursor == "" || len(expireSplitReplay.Changes) != 0 {
			t.Fatalf("replay after expiry + landing group split = %+v, want history_gap with usable cursor and no changes", expireSplitReplay)
		}
		afterExpireSplitResyncReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r3.runnerID},
			Cursor:         expireSplitReplay.Cursor,
			TimeoutSeconds: &zero,
		})
		if err != nil {
			t.Fatal(err)
		}
		afterExpireSplitResync := decodeRunnerWaitMCPResult(t, afterExpireSplitResyncReply)
		if afterExpireSplitResync.ResyncRequired || len(afterExpireSplitResync.Changes) != 0 {
			t.Fatalf("after expiry + landing group split resync = %+v, want idle", afterExpireSplitResync)
		}
	} else {
		if len(expireSplitReplay.Changes) != 2 ||
			expireSplitReplay.Changes[0].OccupiedSlots != 1 || !slices.Contains(expireSplitReplay.Changes[0].ChangedFields, "occupied_slots") ||
			expireSplitReplay.Changes[1].OccupiedSlots != 2 || !slices.Contains(expireSplitReplay.Changes[1].ChangedFields, "occupied_slots") {
			t.Fatalf("replay after expiry + landing group split = %+v, want ordered occupied_slots 1 then 2 or history_gap", expireSplitReplay)
		}
	}
}

func TestWaitForChangesRunnerLongReleaseReplayAndTimeoutRecheck(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var waitTimers []chan time.Time
	h, clk := newHostedRunnerWait(t, func(cfg *hubfixture.Config) {
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 25*time.Second {
						ch := make(chan time.Time, 1)
						mu.Lock()
						waitTimers = append(waitTimers, ch)
						mu.Unlock()
						return hubdeps.Timer{C: ch, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					timer := time.NewTimer(dur)
					return hubdeps.Timer{C: timer.C, Reset: func(d time.Duration) { timer.Reset(d) }, Stop: func() { timer.Stop() }}
				},
			},
		})
	})

	const oldLongVersion = "0.210.0-rc.1+abcdef123456"
	const newLongVersion = "0.211.0-rc.1+fedcba654321"
	token := seedRunnerWaitAdmin(t, h, "admin", "admin@example.test", "runner-wait-long-ver", "admin", "admin")
	r := seedWaitRunner(t, h, "long_ver", 2, oldLongVersion)
	lease := seedRunnerActiveLease(t, h, r, 901, "lease_long_ver")
	mcpPath := hubfixture.MCPPath(h.Primary)

	zero := 0
	bootReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r.runnerID},
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	boot := decodeRunnerWaitMCPResult(t, bootReply)

	clk.Advance(5 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "completed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Second)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), r.runnerID, makeVerifiedUpdateObservation(newLongVersion, clk.Now()))
	}); err != nil {
		t.Fatal(err)
	}

	replayReply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
		RunnerIDs:      []string{r.runnerID},
		Cursor:         boot.Cursor,
		TimeoutSeconds: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	replay := decodeRunnerWaitMCPResult(t, replayReply)
	if replay.ResyncRequired || len(replay.Changes) != 2 {
		t.Fatalf("long release drain+upgrade replay = %+v, want 2 changes without resync", replay)
	}
	if replay.Changes[0].OccupiedSlots != 0 || replay.Changes[0].VerifiedRunningRelease != oldLongVersion || !slices.Contains(replay.Changes[0].ChangedFields, "occupied_slots") {
		t.Fatalf("first change = %+v, want occupied_slots=0 with %s", replay.Changes[0], oldLongVersion)
	}
	if replay.Changes[1].VerifiedRunningRelease != newLongVersion || !slices.Contains(replay.Changes[1].ChangedFields, "verified_running_release") {
		t.Fatalf("second change = %+v, want verified_running_release=%s", replay.Changes[1], newLongVersion)
	}

	timeout := 25
	waitCh := make(chan waitMCPOutcome, 1)
	go func() {
		reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), mcpPath, token, operatortool.WaitForChangesArguments{
			RunnerIDs:      []string{r.runnerID},
			Cursor:         replay.Cursor,
			TimeoutSeconds: &timeout,
		})
		waitCh <- waitMCPOutcome{reply: reply, err: err}
	}()

	var waitTimer chan time.Time
	testenv.WaitUntil(t, t.Context(), func() error {
		mu.Lock()
		defer mu.Unlock()
		if len(waitTimers) == 0 {
			return fmt.Errorf("waiter timer not registered")
		}
		waitTimer = waitTimers[len(waitTimers)-1]
		return nil
	})

	clk.Advance(runnerauth.HeartbeatTimeout + time.Second)
	waitTimer <- clk.Now()

	outcome := <-waitCh
	if outcome.err != nil {
		t.Fatalf("timeout recheck wait error = %v", outcome.err)
	}
	got := decodeRunnerWaitMCPResult(t, outcome.reply)
	if got.TimedOut || got.ResyncRequired || len(got.Changes) != 1 || got.Changes[0].ConnectionStatus != "offline" || !slices.Contains(got.Changes[0].ChangedFields, "connection_status") {
		t.Fatalf("timeout recheck after offline transition = %+v, want connection_status=offline change instead of timed_out", got)
	}
}
