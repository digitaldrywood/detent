package runnerfleet_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerSelfPauseResumeWithLiveLeaseAndSecondRunner(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{Clock: func() time.Time { return now }})

	macRunner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	macRunner.Enroll(t)
	macRunner.ReportCapacity(t)

	otherRunner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	otherRunner.Enroll(t)
	otherRunner.ReportCapacity(t)

	descriptor := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)

	var available runnerauth.Runner
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, macRunner.IdentityPath()+"/routing", macRunner.Redemption.Credential, nil), &available)
	if available.State != "active" || available.Used != 0 || available.CapacityLimit < 1 {
		t.Fatalf("initial status = state:%s used:%d limit:%d", available.State, available.Used, available.CapacityLimit)
	}

	firstItem := f.Create(t, "Active job on paused Mac")
	secondItem := f.Create(t, "Queued job for second runner")

	claimFirst := tracker.NativeClaim{
		PolicyID:      descriptor.ID,
		WorkItemID:    firstItem.WorkItemID,
		MachineID:     macRunner.Binding.MachineID,
		SessionID:     "mac-session-1",
		TTLSeconds:    600,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration"},
	}
	var firstLease tracker.NativeLease
	claimResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", macRunner.Redemption.Credential, claimFirst)
	hubfixture.RequireStatus(t, claimResp, http.StatusOK)
	hubfixture.Decode(t, claimResp, &firstLease)

	var busy runnerauth.Runner
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, macRunner.IdentityPath()+"/routing", macRunner.Redemption.Credential, nil), &busy)
	if busy.State != "active" || busy.Used != 1 || len(busy.Leases) != 1 {
		t.Fatalf("busy status = state:%s used:%d leases:%d", busy.State, busy.Used, len(busy.Leases))
	}

	var paused runnerauth.Runner
	pauseResp := f.Hub.Request(t, http.MethodPut, macRunner.IdentityPath()+"/state", macRunner.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
		State:            "draining",
		ExpectedRevision: busy.Revision,
		IdempotencyKey:   "pause-mac-1",
	})
	hubfixture.RequireStatus(t, pauseResp, http.StatusOK)
	hubfixture.Decode(t, pauseResp, &paused)
	if paused.State != "draining" || paused.Used != 1 || len(paused.Leases) != 1 || paused.Revision != busy.Revision+1 {
		t.Fatalf("paused status = state:%s used:%d leases:%d rev:%d", paused.State, paused.Used, len(paused.Leases), paused.Revision)
	}

	// Replaying the same idempotency key succeeds without mutating revision again.
	var replayed runnerauth.Runner
	replayResp := f.Hub.Request(t, http.MethodPut, macRunner.IdentityPath()+"/state", macRunner.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
		State:            "draining",
		ExpectedRevision: busy.Revision,
		IdempotencyKey:   "pause-mac-1",
	})
	hubfixture.RequireStatus(t, replayResp, http.StatusOK)
	hubfixture.Decode(t, replayResp, &replayed)
	if replayed.State != "draining" || replayed.Revision != paused.Revision {
		t.Fatalf("replayed pause = state:%s rev:%d, want draining rev:%d", replayed.State, replayed.Revision, paused.Revision)
	}

	// Paused runner cannot claim new work.
	claimSecondOnMac := claimFirst
	claimSecondOnMac.WorkItemID = secondItem.WorkItemID
	claimSecondOnMac.SessionID = "mac-session-2"
	refusedClaim := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", macRunner.Redemption.Credential, claimSecondOnMac)
	if refusedClaim.Code == http.StatusOK {
		t.Fatalf("paused runner claimed new work: %s", refusedClaim.Body.String())
	}

	// Active lease on the paused runner continues and can renew and release cleanly.
	renewResp := f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(firstLease.ID)+"/renew", macRunner.Redemption.Credential, tracker.NativeLeaseMutation{
		FencingToken: firstLease.FencingToken,
		TTLSeconds:   600,
	})
	hubfixture.RequireStatus(t, renewResp, http.StatusOK)

	// Second runner is unaffected and claims queued work.
	claimSecondOnOther := tracker.NativeClaim{
		PolicyID:      descriptor.ID,
		WorkItemID:    secondItem.WorkItemID,
		MachineID:     otherRunner.Binding.MachineID,
		SessionID:     "other-session-1",
		TTLSeconds:    600,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration"},
	}
	otherClaimResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", otherRunner.Redemption.Credential, claimSecondOnOther)
	hubfixture.RequireStatus(t, otherClaimResp, http.StatusOK)

	// Resume restores eligibility.
	var resumed runnerauth.Runner
	resumeResp := f.Hub.Request(t, http.MethodPut, macRunner.IdentityPath()+"/state", macRunner.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
		State:            "active",
		ExpectedRevision: paused.Revision,
		IdempotencyKey:   "resume-mac-1",
	})
	hubfixture.RequireStatus(t, resumeResp, http.StatusOK)
	hubfixture.Decode(t, resumeResp, &resumed)
	if resumed.State != "active" || resumed.Revision != paused.Revision+1 {
		t.Fatalf("resumed status = state:%s rev:%d, want active rev:%d", resumed.State, resumed.Revision, paused.Revision+1)
	}

	thirdItem := f.Create(t, "Queued job after resume")
	claimThird := claimFirst
	claimThird.WorkItemID = thirdItem.WorkItemID
	claimThird.SessionID = "mac-session-3"
	resumedClaimResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", macRunner.Redemption.Credential, claimThird)
	hubfixture.RequireStatus(t, resumedClaimResp, http.StatusOK)
}

func TestRunnerSelfStatePreservesOperatorPermissionsAndIndependentHolds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{Clock: func() time.Time { return now }})

	runnerA := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerA.Enroll(t)
	runnerB := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerB.Enroll(t)

	// Configure an independent availability window and an update request on runnerA.
	updateReq := &runnerauth.UpdateRequest{
		ID:                    "upd_hold_1",
		Version:               "1.9.0",
		ExpectedBuildRevision: strings.Repeat("a", 64),
		Service:               "detent",
		RequestedAt:           now,
		Release:               true,
	}
	if err := f.Hub.Config.TenantRepository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		identity, err := w.RunnerIdentity(t.Context(), runnerA.Binding.RunnerID)
		if err != nil {
			return err
		}
		identity.Availability.Timezone = "UTC"
		identity.Availability.Windows = []string{"Mon-Fri 09:00-17:00"}
		if err := w.UpdateRunnerRouting(t.Context(), identity.Revision, identity); err != nil {
			return err
		}
		return w.CreateRunnerUpdateRequest(t.Context(), runnerstore.UpdateRequestRecord{
			OrganizationID: f.Project.OrganizationID,
			RunnerID:       runnerA.Binding.RunnerID,
			Request:        *updateReq,
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Pause + resume must preserve independent update hold and availability routing.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{State: "draining"}), http.StatusOK)
	var afterResume runnerauth.Runner
	resumeResp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{State: "active"})
	hubfixture.RequireStatus(t, resumeResp, http.StatusOK)
	hubfixture.Decode(t, resumeResp, &afterResume)
	var storedUpdate runnerstore.UpdateRequestRecord
	if err := f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		storedUpdate, err = r.RunnerUpdateRequest(t.Context(), updateReq.ID)
		return err
	}); err != nil {
		t.Fatalf("read update request after pause/resume: %v", err)
	}
	if storedUpdate.Request.ID != updateReq.ID || storedUpdate.Request.Version != updateReq.Version {
		t.Fatalf("update request lost across pause/resume: %+v", storedUpdate.Request)
	}
	if len(afterResume.Availability.Windows) != 1 || afterResume.Availability.Windows[0] != "Mon-Fri 09:00-17:00" {
		t.Fatalf("availability lost across pause/resume: %+v", afterResume.Availability)
	}

	// Table of permission, hold, and validation boundaries.
	t.Run("runner cannot mutate another runner", func(t *testing.T) {
		resp := f.Hub.Request(t, http.MethodPut, runnerB.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{State: "draining"})
		hubfixture.RequireStatus(t, resp, http.StatusNotFound)
		other, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, runnerB.Binding.RunnerID)
		if err != nil || other.State != "active" {
			t.Fatalf("other runner state mutated: state=%s err=%v", other.State, err)
		}
	})

	t.Run("runner cannot call fleet admin routing endpoint", func(t *testing.T) {
		resp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/routing", runnerA.Redemption.Credential, runnerauth.RoutingChange{
			ExpectedRevision: afterResume.Revision,
			Routing:          afterResume.Routing,
		})
		hubfixture.RequireStatus(t, resp, http.StatusForbidden)
	})

	t.Run("runner cannot set disabled or invalid state", func(t *testing.T) {
		for _, bad := range []string{"", "disabled", "paused", "unknown"} {
			resp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{State: bad})
			hubfixture.RequireStatus(t, resp, http.StatusUnprocessableEntity)
		}
	})

	t.Run("stale expected revision returns conflict", func(t *testing.T) {
		resp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
			State:            "draining",
			ExpectedRevision: 1,
		})
		hubfixture.RequireStatus(t, resp, http.StatusConflict)
	})

	t.Run("idempotency key mismatch returns conflict", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
			State:          "draining",
			IdempotencyKey: "conflict-key",
		}), http.StatusOK)
		resp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{
			State:          "active",
			IdempotencyKey: "conflict-key",
		})
		hubfixture.RequireStatus(t, resp, http.StatusConflict)
	})

	t.Run("operator disabled hold cannot be overridden by runner self-resume", func(t *testing.T) {
		current, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, runnerA.Binding.RunnerID)
		if err != nil {
			t.Fatal(err)
		}
		disabledRouting := current.Routing
		disabledRouting.State = "disabled"
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/routing", hubfixture.AdminToken, runnerauth.RoutingChange{
			ExpectedRevision: current.Revision,
			Routing:          disabledRouting,
		}), http.StatusOK)

		for _, target := range []string{"active", "draining"} {
			resp := f.Hub.Request(t, http.MethodPut, runnerA.IdentityPath()+"/state", runnerA.Redemption.Credential, runnerfleet.RunnerSelfStateRequest{State: target})
			hubfixture.RequireStatus(t, resp, http.StatusForbidden)
		}

		after, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, runnerA.Binding.RunnerID)
		if err != nil || after.State != "disabled" {
			t.Fatalf("operator disabled hold was bypassed: state=%s err=%v", after.State, err)
		}
	})
}
