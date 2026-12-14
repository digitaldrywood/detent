package claim_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/claim"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type hydrateSource struct {
	released     []tracker.LeaseID
	failures     map[tracker.NativeWorkItemID]error
	releaseFails map[tracker.LeaseID]error
}

func (s *hydrateSource) Recovery(_ context.Context, item tracker.NativeWorkItemID) (tracker.NativeRecovery, error) {
	return tracker.NativeRecovery{}, s.failures[item]
}

func (s *hydrateSource) Release(_ context.Context, lease tracker.NativeLease, _ string) error {
	s.released = append(s.released, lease.ID)
	return s.releaseFails[lease.ID]
}

func (s *hydrateSource) Forget(tracker.NativeLease) {}

func (s *hydrateSource) Intake(context.Context, tracker.NativeLease, tracker.NativeIssue) error {
	return nil
}

func TestHydrateLaterClaimRefusal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		err      error
		retained int
	}{
		{"later candidate not found keeps won lease", &api.APIError{Status: http.StatusNotFound, Code: "not_found"}, 1},
		{"later candidate contract refusal keeps won lease", &api.APIError{Status: http.StatusConflict, Code: "issue_contract_unsatisfied"}, 1},
		{"later candidate revision conflict keeps won lease", &api.APIError{Status: http.StatusConflict, Code: "revision_conflict"}, 1},
		{"later candidate storage unreachable keeps won lease", &api.APIError{Status: http.StatusServiceUnavailable, Code: "storage_unreachable"}, 1},
		{"machine not found releases won lease", &api.APIError{Status: http.StatusNotFound, Code: "machine_not_found"}, 0},
		{"unknown conflict releases won lease", &api.APIError{Status: http.StatusConflict, Code: "selector_mismatch"}, 0},
		{"unauthorized releases won lease", &api.APIError{Status: http.StatusUnauthorized, Code: "unauthorized"}, 0},
		{"policy mismatch releases won lease", &api.APIError{Status: http.StatusConflict, Code: "policy_mismatch"}, 0},
		{"runner draining releases won lease", &api.APIError{Status: http.StatusConflict, Code: "runner_draining"}, 0},
		{"lost claim releases won lease", &api.APIError{Status: http.StatusConflict, Code: "stale_fencing_token"}, 0},
	} {
		for _, mode := range []string{"claim", "recovery", "recovery_release_lost"} {
			recovery := mode != "claim"
			t.Run(fmt.Sprintf("%s/%s", test.name, mode), func(t *testing.T) {
				t.Parallel()
				source := &hydrateSource{}
				lease := tracker.NativeLease{ID: "lease-won", WorkItemID: "wi_won", FencingToken: 3}
				leases := []tracker.NativeLease{lease}
				cycleErr := test.err
				if recovery {
					refused := tracker.NativeLease{ID: "lease-refused", WorkItemID: "wi_refused", FencingToken: 4}
					leases = []tracker.NativeLease{refused, lease}
					source.failures = map[tracker.NativeWorkItemID]error{refused.WorkItemID: test.err}
					cycleErr = nil
					if mode == "recovery_release_lost" {
						source.releaseFails = map[tracker.LeaseID]error{refused.ID: &api.APIError{Status: http.StatusConflict, Code: "stale_fencing_token"}}
					}
				}
				result, err := claim.Hydrate(t.Context(), source, leases, false, cycleErr)
				if len(result.Candidates) != test.retained {
					t.Fatalf("retained=%d want %d error=%v", len(result.Candidates), test.retained, err)
				}
				wantReleased := len(leases)
				if test.retained == 1 {
					wantReleased = len(leases) - 1
					if err != nil || len(source.released) != wantReleased || !errors.Is(result.Degraded, test.err) || result.Candidates[0].Lease.ID != lease.ID {
						t.Fatalf("result=%+v released=%v error=%v", result, source.released, err)
					}
					if recovery && source.released[0] != "lease-refused" {
						t.Fatalf("released=%v want only the refused lease", source.released)
					}
					return
				}
				if err == nil || len(source.released) != wantReleased {
					t.Fatalf("released=%v error=%v", source.released, err)
				}
			})
		}
	}
}

func TestHydrateAllStorageUnreachableReturnsSchedulingUnavailable(t *testing.T) {
	t.Parallel()
	for _, reconnecting := range []bool{false, true} {
		name := "claim"
		if reconnecting {
			name = "reconnect"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storageErr := &api.APIError{Status: http.StatusServiceUnavailable, Code: "storage_unreachable"}
			lease := tracker.NativeLease{ID: "lease-1", WorkItemID: "wi_1", FencingToken: 1}
			source := &hydrateSource{failures: map[tracker.NativeWorkItemID]error{lease.WorkItemID: storageErr}}
			result, err := claim.Hydrate(t.Context(), source, []tracker.NativeLease{lease}, reconnecting, nil)
			if len(result.Candidates) != 0 || !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || !errors.Is(err, storageErr) {
				t.Fatalf("result=%+v err=%v, want empty + ErrSchedulingUnavailable/storage_unreachable", result, err)
			}
			wantReleased := 1
			if reconnecting {
				wantReleased = 0
			}
			if len(source.released) != wantReleased {
				t.Fatalf("released=%v want %d", source.released, wantReleased)
			}
		})
	}
	t.Run("not_found followed by storage_unreachable preserves outage", func(t *testing.T) {
		t.Parallel()
		notFoundErr := &api.APIError{Status: http.StatusNotFound, Code: "not_found"}
		storageErr := &api.APIError{Status: http.StatusServiceUnavailable, Code: "storage_unreachable"}
		leases := []tracker.NativeLease{
			{ID: "lease-1", WorkItemID: "wi_1", FencingToken: 1},
			{ID: "lease-2", WorkItemID: "wi_2", FencingToken: 2},
		}
		source := &hydrateSource{failures: map[tracker.NativeWorkItemID]error{
			"wi_1": notFoundErr,
			"wi_2": storageErr,
		}}
		result, err := claim.Hydrate(t.Context(), source, leases, false, nil)
		if len(result.Candidates) != 0 || !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || !errors.Is(err, storageErr) {
			t.Fatalf("result=%+v err=%v, want empty + ErrSchedulingUnavailable/storage_unreachable", result, err)
		}
		if len(source.released) != 2 {
			t.Fatalf("released=%v want 2", source.released)
		}
	})
	t.Run("fatal 403 with storage_unreachable release error is not treated as skippable storage outage", func(t *testing.T) {
		t.Parallel()
		forbiddenErr := &api.APIError{Status: http.StatusForbidden, Code: "forbidden"}
		storageErr := &api.APIError{Status: http.StatusServiceUnavailable, Code: "storage_unreachable"}
		lease := tracker.NativeLease{ID: "lease-1", WorkItemID: "wi_1", FencingToken: 1}
		source := &hydrateSource{
			failures:     map[tracker.NativeWorkItemID]error{"wi_1": forbiddenErr},
			releaseFails: map[tracker.LeaseID]error{"lease-1": storageErr},
		}
		_, err := claim.Hydrate(t.Context(), source, []tracker.NativeLease{lease}, false, nil)
		if err == nil || claim.StorageUnreachable(t.Context(), err) {
			t.Fatalf("err=%v StorageUnreachable=%v, want non-nil non-skippable error", err, claim.StorageUnreachable(t.Context(), err))
		}
	})
}
