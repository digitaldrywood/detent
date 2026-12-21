package runnerupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type lifecycleUpdateCommand struct {
	runnerauth.LifecycleReport
	RequestID string `json:"update_request_id"`
}

func startLifecycle(t *testing.T, f receiptFixture, index int, report runnerauth.LifecycleReport) runnerauth.LifecycleCommand {
	t.Helper()
	path := "/api/v2/organizations/org_startup/runners/" + f.bindings[index].RunnerID + "/lifecycle"
	command := runnerauth.LifecycleCommand{LifecycleReport: report}
	response := performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], command)
	if response.Code == http.StatusConflict {
		var challenge hubapi.Error
		if err := json.Unmarshal(response.Body.Bytes(), &challenge); err != nil || challenge.Code != runnerauth.LifecycleStartGenerationChanged || challenge.CurrentRevision < 1 {
			t.Fatalf("start generation challenge = %s, error = %v", response.Body.String(), err)
		}
		command.PreviousGeneration = int64(challenge.CurrentRevision)
		response = performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], command)
	}
	requireNativeStatus(t, response, http.StatusNoContent)
	return command
}

func TestPostgresRunnerLifecycleTransitions(t *testing.T) {
	for _, test := range []struct {
		name     string
		states   []runnerauth.LifecycleState
		failures []int
	}{
		{"orderly upgrade", []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleReady, runnerauth.LifecycleDraining, runnerauth.LifecycleUpdating, runnerauth.LifecycleShuttingDown, runnerauth.LifecycleStopped, runnerauth.LifecycleStarting}, []int{0, 0, 0, 0, 0, 0, 0}},
		{"repeated start", []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleStarting, runnerauth.LifecycleStarting}, []int{0, 1, 3}},
		{"reported failure", []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleStartFailed}, []int{0, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newReceiptFixture(t)
			for index, binding := range f.bindings {
				path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
				for step, state := range test.states {
					buildRevision := strings.Repeat("a", 40)
					report := runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("process-%d", index), Sequence: int64(step + 1), State: state, Version: "1.2.3", BuildRevision: buildRevision}
					if step > 0 && test.states[step-1] == runnerauth.LifecycleStopped {
						report.ProcessID = "next-process"
						report.Sequence = 1
						report.Version = "1.2.4"
						report.BuildRevision = "next-revision"
					}
					if step > 0 && state == runnerauth.LifecycleStarting && test.states[step-1] == runnerauth.LifecycleStarting {
						report.ProcessID = fmt.Sprintf("process-%d-%d", index, step)
						report.Sequence = 1
					}
					if state == runnerauth.LifecycleStartFailed {
						report.ErrorCode = "startup_error"
					}
					if state == runnerauth.LifecycleUpdating {
						now := time.Now().UTC().Truncate(time.Microsecond)
						build := runnerauth.BuildEvidence{Version: report.Version, Commit: buildRevision, SHA256: strings.Repeat("b", 64), Source: "release", VerifiedRelease: true, OS: "linux", Architecture: "amd64", ObservedAt: now}
						observation := runnerauth.UpdateObservation{Protocol: 1, Service: "detent", Discovery: "unknown", Running: build, ObservedAt: now, ReceivedAt: now}
						observation.Revision = observation.BuildRevision()
						if err := f.service.Repository.WriteTenant(t.Context(), "org_startup", corestore.Serving, func(w tenantstore.Writer) error {
							return w.ReplaceRunnerUpdateObservation(t.Context(), binding.RunnerID, &observation)
						}); err != nil {
							t.Fatal(err)
						}
						seedMonotonicRequest(t, f, index, runnerauth.UpdateRequest{ID: fmt.Sprintf("update_%d", index), RequestedAt: now, Service: "detent", Version: "1.2.4", Release: true, ExpectedBuildRevision: observation.Revision})
						report.TargetVersion = "1.2.4"
					}
					if state == runnerauth.LifecycleShuttingDown {
						report.Reason = "update"
						report.TargetVersion = "1.2.4"
					}
					var body any = report
					switch state {
					case runnerauth.LifecycleStarting:
						body = startLifecycle(t, f, index, report)
					case runnerauth.LifecycleUpdating:
						body = lifecycleUpdateCommand{report, fmt.Sprintf("update_%d", index)}
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], body), http.StatusNoContent)
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], body), http.StatusNoContent)
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						want := state
						wantCode := report.ErrorCode
						if test.failures[step] == 3 {
							want = runnerauth.LifecycleStartFailed
							wantCode = "repeated_start"
						}
						if current == nil || current.State != want || current.Version != report.Version ||
							current.BuildRevision != report.BuildRevision || current.ProcessID != report.ProcessID || current.Sequence != report.Sequence ||
							current.TargetVersion != report.TargetVersion || current.Reason != report.Reason || current.ErrorCode != wantCode || current.LastTransitionAt.IsZero() {
							t.Fatalf("current=%+v want state %s", current, want)
						}
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						if len(history) > 0 && (history[0].LifecycleReport != current.LifecycleReport || !history[0].LastTransitionAt.Equal(current.LastTransitionAt) || history[0].Refusal != "") {
							t.Errorf("history current=%+v state=%+v", history[0], current)
						}
						if len(history) != step+1 {
							t.Fatalf("history=%d want %d", len(history), step+1)
						}
						expectedFailures := test.failures[step]
						if current.ConsecutiveFailedStarts != expectedFailures {
							t.Errorf("step %d failures=%d want %d", step, current.ConsecutiveFailedStarts, expectedFailures)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if test.states[len(test.states)-1] == runnerauth.LifecycleStarting && test.failures[len(test.failures)-1] == 0 {
					first := runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("process-%d", index), Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: strings.Repeat("a", 40)}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], first), http.StatusNoContent)
					stale := first
					stale.Sequence, stale.State, stale.Reason = 99, runnerauth.LifecycleShuttingDown, "signal"
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], stale), http.StatusConflict)
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], stale), http.StatusConflict)
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], lifecycleUpdateCommand{stale, "irrelevant"}), http.StatusConflict)
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						if len(history) != len(test.states)+1 || history[0].Refusal != runnerstore.LifecycleInvalidTransition || history[0].LifecycleReport != stale {
							t.Fatalf("expected one recorded stale-process refusal, history: %+v", history)
						}
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err == nil && (current == nil || current.ProcessID != "next-process" || current.State != runnerauth.LifecycleStarting) {
							t.Errorf("replayed and refused reports changed current process: %+v", current)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					next := runnerauth.LifecycleReport{ProcessID: "next-process", Sequence: 2, State: runnerauth.LifecycleStarting, Version: "1.2.4", BuildRevision: "next-revision"}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], next), http.StatusConflict)
					for sequence := int64(7); sequence <= 70; sequence++ {
						stale.Sequence = sequence
						requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], stale), http.StatusConflict)
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], first), http.StatusNoContent)
					next.State = runnerauth.LifecycleReady
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], next), http.StatusConflict)
					next.Sequence++
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], next), http.StatusNoContent)
					inheritedShutdown := next
					inheritedShutdown.Sequence++
					inheritedShutdown.State = runnerauth.LifecycleShuttingDown
					inheritedShutdown.Reason = "update"
					inheritedShutdown.TargetVersion = "1.2.4"
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], inheritedShutdown), http.StatusConflict)
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						if current == nil || current.ProcessID != "next-process" || current.State != runnerauth.LifecycleReady || current.Sequence != next.Sequence {
							t.Errorf("inherited update shutdown changed ready replacement: %+v", current)
						}
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						if len(history) != len(test.states)+1+64 {
							t.Errorf("bounded history has %d rows, want %d", len(history), len(test.states)+1+64)
						}
						if len(history) == 0 || history[0].Refusal != runnerstore.LifecycleInvalidTransition || history[0].LifecycleReport != inheritedShutdown {
							t.Errorf("expected recorded inherited update shutdown refusal, history[0]=%+v", history[0])
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[1-index], runnerauth.LifecycleReport{ProcessID: "other", Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: "revision"}), http.StatusUnauthorized)
			}
		})
	}
	t.Run("pre-start refusal preserved across handoff", func(t *testing.T) {
		for _, tc := range []struct {
			name                string
			refuseCurrentBefore bool
			refuseCurrentAfter  bool
			wantRefusalCount    int
		}{
			{name: "empty slot", wantRefusalCount: 1},
			{name: "occupied slot", refuseCurrentBefore: true, wantRefusalCount: 2},
			{name: "current refusal after pre-start refusal", refuseCurrentAfter: true, wantRefusalCount: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newReceiptFixture(t)
				for index, binding := range f.bindings {
					path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
					processA := runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("process-a-%d", index), Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: strings.Repeat("a", 40)}
					startLifecycle(t, f, index, processA)

					processARefusal := processA
					processARefusal.Sequence = 2
					if tc.refuseCurrentBefore {
						requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], processARefusal), http.StatusConflict)
					}

					prematureReady := runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("process-b-%d", index), Sequence: 2, State: runnerauth.LifecycleReady, Version: "1.2.3", BuildRevision: strings.Repeat("b", 40)}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], prematureReady), http.StatusConflict)

					if tc.refuseCurrentAfter {
						requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], processARefusal), http.StatusConflict)
					}

					processBStart := prematureReady
					processBStart.Sequence = 1
					processBStart.State = runnerauth.LifecycleStarting
					startLifecycle(t, f, index, processBStart)

					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], prematureReady), http.StatusConflict)

					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						if current == nil || current.ProcessID != processBStart.ProcessID || current.State != runnerauth.LifecycleStarting || current.Sequence != 1 {
							t.Fatalf("replayed pre-start refusal changed current owner: %+v", current)
						}
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						var refusals []runnerstore.LifecycleTransition
						var bRefusals []runnerstore.LifecycleTransition
						for _, entry := range history {
							if entry.Refusal != "" {
								refusals = append(refusals, entry)
								if entry.ProcessID == prematureReady.ProcessID {
									bRefusals = append(bRefusals, entry)
								}
							}
						}
						if len(refusals) != tc.wantRefusalCount || len(bRefusals) != 1 || bRefusals[0].Refusal != runnerstore.LifecycleInvalidTransition || bRefusals[0].LifecycleReport != prematureReady {
							t.Fatalf("expected %d typed refusals including one for %+v, got refusals=%+v history=%+v", tc.wantRefusalCount, prematureReady, refusals, history)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}

					freshReady := prematureReady
					freshReady.Sequence = 3
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], freshReady), http.StatusNoContent)
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						if current == nil || current.ProcessID != freshReady.ProcessID || current.State != runnerauth.LifecycleReady || current.Sequence != 3 {
							t.Fatalf("fresh sequence did not advance runner to ready: %+v", current)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
		t.Run("evicted before start", func(t *testing.T) {
			f := newReceiptFixture(t)
			for index, binding := range f.bindings {
				path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
				var firstPremature runnerauth.LifecycleReport
				for n := range 65 {
					premature := runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-pre-%d-%d", index, n),
						Sequence:      2,
						State:         runnerauth.LifecycleReady,
						Version:       "1.2.3",
						BuildRevision: strings.Repeat("b", 40),
					}
					if n == 0 {
						firstPremature = premature
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], premature), http.StatusConflict)
				}

				firstStart := firstPremature
				firstStart.Sequence = 1
				firstStart.State = runnerauth.LifecycleStarting
				startLifecycle(t, f, index, firstStart)

				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], firstPremature), http.StatusConflict)

				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.ProcessID != firstStart.ProcessID || current.State != runnerauth.LifecycleStarting || current.Sequence != 1 {
						t.Fatalf("replayed evicted pre-start refusal changed current owner: %+v", current)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				freshReady := firstPremature
				freshReady.Sequence = 3
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], freshReady), http.StatusNoContent)
				var readyBefore runnerauth.Lifecycle
				var historyBefore []runnerstore.LifecycleTransition
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.ProcessID != freshReady.ProcessID || current.State != runnerauth.LifecycleReady || current.Sequence != 3 {
						t.Fatalf("fresh sequence did not advance runner to ready: %+v", current)
					}
					readyBefore = *current
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					historyBefore = history
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], firstPremature), http.StatusConflict)
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.LifecycleReport != readyBefore.LifecycleReport || !current.LastTransitionAt.Equal(readyBefore.LastTransitionAt) {
						t.Fatalf("replayed evicted pre-start refusal after ready changed state: got=%+v want=%+v", current, readyBefore)
					}
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					if !slices.EqualFunc(history, historyBefore, func(left, right runnerstore.LifecycleTransition) bool {
						return left.LifecycleReport == right.LifecycleReport && left.LastTransitionAt.Equal(right.LastTransitionAt) && left.Refusal == right.Refusal && left.RolloutRequestID == right.RolloutRequestID
					}) {
						t.Fatalf("replayed evicted pre-start refusal after ready changed history: got=%+v want=%+v", history, historyBefore)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				unseenStart := runnerauth.LifecycleReport{
					ProcessID:     fmt.Sprintf("process-unseen-%d", index),
					Sequence:      1,
					State:         runnerauth.LifecycleStarting,
					Version:       "1.2.3",
					BuildRevision: strings.Repeat("b", 40),
				}
				startLifecycle(t, f, index, unseenStart)

				unseenReady := unseenStart
				unseenReady.Sequence = 2
				unseenReady.State = runnerauth.LifecycleReady
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], unseenReady), http.StatusNoContent)
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.ProcessID != unseenReady.ProcessID || current.State != runnerauth.LifecycleReady || current.Sequence != 2 {
						t.Fatalf("unseen process did not reach ready at sequence 2: %+v", current)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
		t.Run("evicted refused start", func(t *testing.T) {
			f := newReceiptFixture(t)
			for index, binding := range f.bindings {
				path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
				processA := runnerauth.LifecycleReport{
					ProcessID:     fmt.Sprintf("process-start-a-%d", index),
					Sequence:      1,
					State:         runnerauth.LifecycleStarting,
					Version:       "1.2.3",
					BuildRevision: strings.Repeat("a", 40),
				}
				startLifecycle(t, f, index, processA)

				refusedStart := runnerauth.LifecycleCommand{
					LifecycleReport: runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-start-future-%d", index),
						Sequence:      1,
						State:         runnerauth.LifecycleStarting,
						Version:       "1.2.3",
						BuildRevision: strings.Repeat("b", 40),
					},
					PreviousGeneration: 2,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], refusedStart), http.StatusConflict)

				mixedPremature := runnerauth.LifecycleReport{
					ProcessID:     fmt.Sprintf("process-start-mixed-%d", index),
					Sequence:      2,
					State:         runnerauth.LifecycleReady,
					Version:       "1.2.3",
					BuildRevision: strings.Repeat("c", 40),
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], mixedPremature), http.StatusConflict)

				for n := range 65 {
					evict := runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-evict-start-%d-%d", index, n),
						Sequence:      2,
						State:         runnerauth.LifecycleReady,
						Version:       "1.2.3",
						BuildRevision: strings.Repeat("d", 40),
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], evict), http.StatusConflict)
				}

				mixedRefusedStart := runnerauth.LifecycleCommand{
					LifecycleReport: runnerauth.LifecycleReport{
						ProcessID:     mixedPremature.ProcessID,
						Sequence:      1,
						State:         runnerauth.LifecycleStarting,
						Version:       mixedPremature.Version,
						BuildRevision: mixedPremature.BuildRevision,
					},
					PreviousGeneration: 3,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], mixedRefusedStart), http.StatusConflict)

				for n := range 65 {
					evict := runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-evict-mixed-%d-%d", index, n),
						Sequence:      2,
						State:         runnerauth.LifecycleReady,
						Version:       "1.2.3",
						BuildRevision: strings.Repeat("e", 40),
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], evict), http.StatusConflict)
				}

				processB := runnerauth.LifecycleReport{
					ProcessID:     fmt.Sprintf("process-start-b-%d", index),
					Sequence:      1,
					State:         runnerauth.LifecycleStarting,
					Version:       "1.2.3",
					BuildRevision: strings.Repeat("f", 40),
				}
				startLifecycle(t, f, index, processB)

				var ownerBefore runnerauth.Lifecycle
				var historyBefore []runnerstore.LifecycleTransition
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.ProcessID != processB.ProcessID || current.State != runnerauth.LifecycleStarting || current.Sequence != 1 {
						t.Fatalf("unexpected current owner before replay: %+v", current)
					}
					ownerBefore = *current
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					historyBefore = history
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], refusedStart), http.StatusConflict)

				replayZero := refusedStart
				replayZero.PreviousGeneration = 0
				zeroResp := performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], replayZero)
				requireNativeStatus(t, zeroResp, http.StatusConflict)
				var zeroErr hubapi.Error
				if err := json.Unmarshal(zeroResp.Body.Bytes(), &zeroErr); err != nil {
					t.Fatalf("decode refused start conflict: %v (%s)", err, zeroResp.Body.String())
				}
				if zeroErr.Code == runnerauth.LifecycleStartGenerationChanged {
					t.Fatalf("evicted refused start received generation challenge: %+v", zeroErr)
				}

				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.LifecycleReport != ownerBefore.LifecycleReport || !current.LastTransitionAt.Equal(ownerBefore.LastTransitionAt) {
						t.Fatalf("replayed evicted refused start changed owner: got=%+v want=%+v", current, ownerBefore)
					}
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					if !slices.EqualFunc(history, historyBefore, func(left, right runnerstore.LifecycleTransition) bool {
						return left.LifecycleReport == right.LifecycleReport && left.LastTransitionAt.Equal(right.LastTransitionAt) && left.Refusal == right.Refusal && left.RolloutRequestID == right.RolloutRequestID
					}) {
						t.Fatalf("replayed evicted refused start changed history: got=%+v want=%+v", history, historyBefore)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				processC := runnerauth.LifecycleReport{
					ProcessID:     fmt.Sprintf("process-start-c-%d", index),
					Sequence:      1,
					State:         runnerauth.LifecycleStarting,
					Version:       "1.2.3",
					BuildRevision: strings.Repeat("1", 40),
				}
				startLifecycle(t, f, index, processC)

				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					ownerBefore = *current
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					historyBefore = history
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], mixedRefusedStart), http.StatusConflict)
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(runnerstore.LifecycleReader)
					current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					if current == nil || current.LifecycleReport != ownerBefore.LifecycleReport || !current.LastTransitionAt.Equal(ownerBefore.LastTransitionAt) {
						t.Fatalf("replayed evicted mixed refused start changed owner: got=%+v want=%+v", current, ownerBefore)
					}
					history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
					if err != nil {
						return err
					}
					if !slices.EqualFunc(history, historyBefore, func(left, right runnerstore.LifecycleTransition) bool {
						return left.LifecycleReport == right.LifecycleReport && left.LastTransitionAt.Equal(right.LastTransitionAt) && left.Refusal == right.Refusal && left.RolloutRequestID == right.RolloutRequestID
					}) {
						t.Fatalf("replayed evicted mixed refused start changed history: got=%+v want=%+v", history, historyBefore)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
	t.Run("out-of-order gap refusal recorded once", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			handoff          bool
			acceptedCount    int
			higherSequence   int64
			higherCount      int
			interleavedCount int
		}{
			{name: "current owner"},
			{name: "after handoff", handoff: true},
			{name: "distinct refusal slot", higherSequence: 4, higherCount: 1},
			{name: "same modulo slot", higherSequence: 66, higherCount: 1},
			{name: "higher refusal before handoff", higherSequence: 66, higherCount: 1, handoff: true},
			{name: "after refusal eviction", higherSequence: 4, higherCount: 65},
			{name: "after accepted eviction", acceptedCount: 64},
			{name: "after accepted eviction and handoff", acceptedCount: 64, handoff: true},
			{name: "interleaved accepted and refused eviction", interleavedCount: 65},
			{name: "interleaved accepted and refused eviction and handoff", interleavedCount: 65, handoff: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newReceiptFixture(t)
				for index, binding := range f.bindings {
					path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
					post := func(report runnerauth.LifecycleReport, status int) {
						t.Helper()
						requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], report), status)
					}
					read := func() (runnerauth.Lifecycle, []runnerstore.LifecycleTransition) {
						t.Helper()
						var current *runnerauth.Lifecycle
						var history []runnerstore.LifecycleTransition
						err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
							owner := r.(runnerstore.LifecycleReader)
							var err error
							current, err = owner.RunnerLifecycle(t.Context(), binding.RunnerID)
							if err != nil {
								return err
							}
							history, err = owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
							return err
						})
						if err != nil || current == nil {
							t.Fatalf("read lifecycle: current=%+v err=%v", current, err)
						}
						return *current, history
					}
					start := runnerauth.LifecycleReport{ProcessID: "original", Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: strings.Repeat("a", 40)}
					startLifecycle(t, f, index, start)
					ready := start
					ready.Sequence, ready.State = 3, runnerauth.LifecycleReady
					post(ready, http.StatusNoContent)
					wantOwner := ready
					for offset := range tc.acceptedCount {
						next := start
						next.Sequence = 4 + int64(offset)
						if offset%2 == 0 {
							next.State = runnerauth.LifecycleDraining
						} else {
							next.State = runnerauth.LifecycleReady
						}
						post(next, http.StatusNoContent)
						wantOwner = next
					}
					higher := start
					higher.Sequence = tc.higherSequence
					for offset := range tc.higherCount {
						refused := higher
						refused.Sequence = tc.higherSequence + int64(offset)
						post(refused, http.StatusConflict)
					}
					var firstInterleavedRefused runnerauth.LifecycleReport
					for offset := range tc.interleavedCount {
						next := start
						next.Sequence = 4 + int64(offset*2)
						if offset%2 == 0 {
							next.State = runnerauth.LifecycleDraining
						} else {
							next.State = runnerauth.LifecycleReady
						}
						post(next, http.StatusNoContent)
						wantOwner = next

						refused := start
						refused.Sequence = 5 + int64(offset*2)
						refused.State = runnerauth.LifecycleStarting
						if offset == 0 {
							firstInterleavedRefused = refused
						}
						post(refused, http.StatusConflict)
					}
					if tc.handoff {
						wantOwner = start
						wantOwner.ProcessID = "replacement"
						startLifecycle(t, f, index, wantOwner)
					}
					before, history := read()
					if before.LifecycleReport != wantOwner {
						t.Fatalf("current owner = %+v, want %+v", before, wantOwner)
					}
					expectedRefusals := min(tc.higherCount+tc.interleavedCount, 64)
					if tc.interleavedCount > 0 {
						if len(history) != 100 {
							t.Fatalf("expected 100 capped history rows after interleaved eviction, got len=%d", len(history))
						}
					} else {
						accepted := history
						if tc.handoff {
							if len(accepted) == 0 || accepted[0].LifecycleReport != wantOwner || accepted[0].Refusal != "" {
								t.Fatalf("missing accepted handoff: %+v", history)
							}
							accepted = accepted[1:]
						}
						if expectedRefusals > 0 {
							lastHigher := higher
							lastHigher.Sequence = tc.higherSequence + int64(tc.higherCount-1)
							if len(accepted) < expectedRefusals || accepted[0].LifecycleReport != lastHigher || accepted[0].Refusal != runnerstore.LifecycleInvalidTransition {
								t.Fatalf("missing higher refusal: %+v", history)
							}
							accepted = accepted[expectedRefusals:]
						}
						if tc.acceptedCount == 0 {
							if len(accepted) != 2 || accepted[0].LifecycleReport != ready || accepted[0].Refusal != "" || accepted[1].LifecycleReport != start || accepted[1].Refusal != "" {
								t.Fatalf("expected accepted start and ready: %+v", history)
							}
						} else if len(history) != 64 || history[0].LifecycleReport != wantOwner || history[0].Refusal != "" {
							t.Fatalf("expected 64 retained accepted rows with head %+v, got len=%d head=%+v", wantOwner, len(history), history[0])
						}
					}
					gap := start
					gap.Sequence, gap.State = 2, runnerauth.LifecycleDraining
					post(gap, http.StatusConflict)
					current, refused := read()
					wantLen := len(history) + 1
					if expectedRefusals == 64 || len(history) == 100 {
						wantLen = len(history)
					}
					if current != before || len(refused) != wantLen || refused[0].LifecycleReport != gap || refused[0].Refusal != runnerstore.LifecycleInvalidTransition {
						t.Fatalf("gap refusal: current=%+v len=%d want %d head=%+v", current, len(refused), wantLen, refused[0])
					}
					if expectedRefusals < 64 && !slices.Equal(refused[1:], history) {
						t.Fatalf("gap refusal altered prior history: got=%+v want=%+v", refused[1:], history)
					}
					post(gap, http.StatusConflict)
					if tc.acceptedCount > 0 || tc.interleavedCount > 0 {
						post(start, http.StatusConflict)
						post(ready, http.StatusConflict)
					}
					if tc.higherCount > 0 {
						post(higher, http.StatusConflict)
						higher.State = runnerauth.LifecycleDraining
						post(higher, http.StatusConflict)
					}
					if tc.interleavedCount > 0 {
						post(firstInterleavedRefused, http.StatusConflict)
						firstInterleavedRefused.State = runnerauth.LifecycleDraining
						post(firstInterleavedRefused, http.StatusConflict)
					}
					if current, replayed := read(); current != before || !slices.Equal(replayed, refused) {
						t.Fatalf("replay changed owner or history: current=%+v history=%+v", current, replayed)
					}
				}
			})
		}
	})
	t.Run("superseded process refusal with same sequence after handoff", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			refusalsB        int
			wantRefusalCount int
			wantCountBFirst  int
		}{
			{name: "slots available", refusalsB: 1, wantRefusalCount: 2, wantCountBFirst: 1},
			{name: "full refusal history", refusalsB: 64, wantRefusalCount: 64, wantCountBFirst: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newReceiptFixture(t)
				for index, binding := range f.bindings {
					path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
					startA := runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-handoff-a-%d", index),
						Sequence:      1,
						State:         runnerauth.LifecycleStarting,
						Version:       "1.2.3",
						BuildRevision: strings.Repeat("a", 40),
					}
					startLifecycle(t, f, index, startA)
					readyA := startA
					readyA.Sequence = 2
					readyA.State = runnerauth.LifecycleReady
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], readyA), http.StatusNoContent)

					startB := runnerauth.LifecycleReport{
						ProcessID:     fmt.Sprintf("process-handoff-b-%d", index),
						Sequence:      1,
						State:         runnerauth.LifecycleStarting,
						Version:       "1.2.4",
						BuildRevision: strings.Repeat("b", 40),
					}
					startLifecycle(t, f, index, startB)
					readyB := startB
					readyB.Sequence = 2
					readyB.State = runnerauth.LifecycleReady
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], readyB), http.StatusNoContent)

					invalidB := startB
					invalidB.Sequence = 3
					invalidB.State = runnerauth.LifecycleStarting
					for offset := range tc.refusalsB {
						refusedB := invalidB
						refusedB.Sequence = 3 + int64(offset)
						requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], refusedB), http.StatusConflict)
					}

					delayedShutdownA := startA
					delayedShutdownA.Sequence = 3
					delayedShutdownA.State = runnerauth.LifecycleShuttingDown
					delayedShutdownA.Reason = "signal"
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], delayedShutdownA), http.StatusConflict)

					var currentBefore runnerauth.Lifecycle
					var historyBefore []runnerstore.LifecycleTransition
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						if current == nil || current.ProcessID != startB.ProcessID || current.State != runnerauth.LifecycleReady || current.Sequence != 2 {
							t.Fatalf("delayed refusal changed current owner: got=%+v want process %s ready(2)", current, startB.ProcessID)
						}
						currentBefore = *current
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						var countA, countBFirst, totalRefusals int
						for _, entry := range history {
							if entry.Refusal != "" {
								totalRefusals++
							}
							if entry.Refusal == runnerstore.LifecycleInvalidTransition && entry.LifecycleReport == delayedShutdownA {
								countA++
							}
							if entry.Refusal == runnerstore.LifecycleInvalidTransition && entry.LifecycleReport == invalidB {
								countBFirst++
							}
						}
						if totalRefusals != tc.wantRefusalCount || countA != 1 || countBFirst != tc.wantCountBFirst {
							t.Fatalf("refusal history mismatch: totalRefusals=%d want %d, countA=%d want 1, countBFirst=%d want %d", totalRefusals, tc.wantRefusalCount, countA, countBFirst, tc.wantCountBFirst)
						}
						if len(history) != 4+tc.wantRefusalCount || history[0].Refusal != runnerstore.LifecycleInvalidTransition || history[0].LifecycleReport != delayedShutdownA {
							t.Fatalf("expected latest history entry to be A(seq=3) refusal within bound %d, got len=%d first=%+v", 4+tc.wantRefusalCount, len(history), history[0])
						}
						historyBefore = history
						return nil
					}); err != nil {
						t.Fatal(err)
					}

					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], delayedShutdownA), http.StatusConflict)
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], invalidB), http.StatusConflict)
					if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
						owner := r.(runnerstore.LifecycleReader)
						current, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
						if err != nil {
							return err
						}
						if current == nil || current.LifecycleReport != currentBefore.LifecycleReport || !current.LastTransitionAt.Equal(currentBefore.LastTransitionAt) {
							t.Fatalf("replayed refusals changed current owner: got=%+v want=%+v", current, currentBefore)
						}
						history, err := owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
						if err != nil {
							return err
						}
						if !slices.EqualFunc(history, historyBefore, func(left, right runnerstore.LifecycleTransition) bool {
							return left.LifecycleReport == right.LifecycleReport && left.LastTransitionAt.Equal(right.LastTransitionAt) && left.Refusal == right.Refusal && left.RolloutRequestID == right.RolloutRequestID
						}) {
							t.Fatalf("replayed refusals changed history: got=%+v want=%+v", history, historyBefore)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	})
}

func TestPostgresRunnerLifecycleHistoryIsBounded(t *testing.T) {
	f := newReceiptFixture(t)
	for index, binding := range f.bindings {
		path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
		post := func(body any, status int) {
			t.Helper()
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], body), status)
		}
		read := func(wantRows int) (runnerauth.Lifecycle, []runnerstore.LifecycleTransition) {
			t.Helper()
			var current runnerauth.Lifecycle
			var history []runnerstore.LifecycleTransition
			err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
				owner := r.(runnerstore.LifecycleReader)
				lifecycle, err := owner.RunnerLifecycle(t.Context(), binding.RunnerID)
				if err != nil {
					return err
				}
				current = *lifecycle
				history, err = owner.RunnerLifecycleHistory(t.Context(), binding.RunnerID, 100)
				if err == nil && len(history) != wantRows {
					t.Errorf("runner %d history has %d rows, want %d", index, len(history), wantRows)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			return current, history
		}
		report := runnerauth.LifecycleReport{ProcessID: "first-process", Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: "revision"}
		first := startLifecycle(t, f, index, report)
		report.Sequence, report.State = 2, runnerauth.LifecycleReady
		post(report, http.StatusNoContent)
		ready, _ := read(2)
		report.Sequence = 3
		delayedReplay := report
		post(delayedReplay, http.StatusNoContent)
		report.Sequence = 4
		post(report, http.StatusNoContent)
		post(delayedReplay, http.StatusNoContent)
		if current, _ := read(2); current.ProcessID != "first-process" || current.Sequence != 4 || current.State != runnerauth.LifecycleReady || !current.LastTransitionAt.Equal(ready.LastTransitionAt) {
			t.Fatalf("delayed coalesced replay changed owner or history: %+v", current)
		}
		for n := int64(5); n <= 70; n++ {
			report.Sequence = n
			post(report, http.StatusNoContent)
		}
		post(report, http.StatusNoContent)
		post(delayedReplay, http.StatusNoContent)
		if current, _ := read(2); current.ProcessID != "first-process" || current.Sequence != 70 || current.State != runnerauth.LifecycleReady || !current.LastTransitionAt.Equal(ready.LastTransitionAt) {
			t.Errorf("coalesced receipt moved the transition time or failed to advance the fence: %+v", current)
		}
		for range 34 {
			report.Sequence++
			report.State = runnerauth.LifecycleDraining
			post(report, http.StatusNoContent)
			report.Sequence++
			report.State = runnerauth.LifecycleReady
			post(report, http.StatusNoContent)
		}
		sameHistory := func(a, b []runnerstore.LifecycleTransition) bool {
			return slices.EqualFunc(a, b, func(left, right runnerstore.LifecycleTransition) bool {
				return left.LifecycleReport == right.LifecycleReport && left.LastTransitionAt.Equal(right.LastTransitionAt) && left.Refusal == right.Refusal && left.RolloutRequestID == right.RolloutRequestID
			})
		}
		beforeReplay, beforeHistory := read(64)
		post(delayedReplay, http.StatusConflict)
		if current, afterHistory := read(64); current.LifecycleReport != beforeReplay.LifecycleReport || !current.LastTransitionAt.Equal(beforeReplay.LastTransitionAt) || !sameHistory(afterHistory, beforeHistory) {
			t.Fatalf("evicted accepted replay changed owner or history: current=%+v want=%+v history=%+v", current, beforeReplay, afterHistory)
		}
		report.ProcessID, report.Sequence, report.State = "new-process", 1, runnerauth.LifecycleStarting
		startLifecycle(t, f, index, report)
		beforeReplacementReplay, beforeReplacementHistory := read(64)
		post(delayedReplay, http.StatusConflict)
		if current, afterHistory := read(64); current.LifecycleReport != beforeReplacementReplay.LifecycleReport || !current.LastTransitionAt.Equal(beforeReplacementReplay.LastTransitionAt) || !sameHistory(afterHistory, beforeReplacementHistory) {
			t.Fatalf("evicted accepted replay after replacement changed owner or history: current=%+v want=%+v history=%+v", current, beforeReplacementReplay, afterHistory)
		}
		post(first, http.StatusConflict)
		if current, afterHistory := read(64); current.LifecycleReport != beforeReplacementReplay.LifecycleReport || !current.LastTransitionAt.Equal(beforeReplacementReplay.LastTransitionAt) || !sameHistory(afterHistory, beforeReplacementHistory) {
			t.Fatalf("evicted start receipt changed the current process or history: current=%+v want=%+v history=%+v", current, beforeReplacementReplay, afterHistory)
		}
		earlierRefusal := runnerauth.LifecycleReport{ProcessID: "new-process", Sequence: 2, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: "revision"}
		post(earlierRefusal, http.StatusConflict)
		newerRefusal := earlierRefusal
		newerRefusal.Sequence = 66
		post(newerRefusal, http.StatusConflict)
		_, history := read(66)
		if len(history) == 0 || history[0].Refusal != runnerstore.LifecycleInvalidTransition || history[0].LifecycleReport != newerRefusal {
			t.Fatalf("expected newer refusal at head of history, got %+v", history)
		}
		newerRecordedAt := history[0].LastTransitionAt
		post(earlierRefusal, http.StatusConflict)
		if current, after := read(66); current.LifecycleReport != report || len(after) == 0 || after[0].LifecycleReport != newerRefusal || after[0].Refusal != runnerstore.LifecycleInvalidTransition || !after[0].LastTransitionAt.Equal(newerRecordedAt) {
			t.Fatalf("replayed earlier refusal overwrote newer refusal: current=%+v history=%+v", current, after)
		}
		thirdStart := runnerauth.LifecycleReport{ProcessID: "third-process", Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: "revision"}
		startLifecycle(t, f, index, thirdStart)
		thirdRefusal := runnerauth.LifecycleReport{ProcessID: "third-process", Sequence: 2, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: "revision"}
		post(thirdRefusal, http.StatusConflict)
		_, history = read(67)
		if len(history) == 0 || history[0].Refusal != runnerstore.LifecycleInvalidTransition || history[0].LifecycleReport != thirdRefusal {
			t.Fatalf("expected current-process refusal at head of history, got %+v", history)
		}
		thirdRecordedAt := history[0].LastTransitionAt
		post(earlierRefusal, http.StatusConflict)
		post(newerRefusal, http.StatusConflict)
		if current, after := read(67); current.LifecycleReport != thirdStart || len(after) == 0 || after[0].LifecycleReport != thirdRefusal || after[0].Refusal != runnerstore.LifecycleInvalidTransition || !after[0].LastTransitionAt.Equal(thirdRecordedAt) {
			t.Fatalf("replayed stale-process refusal overwrote current-process refusal: current=%+v history=%+v", current, after)
		}
		replacement := thirdStart
		replacement.Sequence = 2
		for range 32 {
			replacement.Sequence++
			replacement.State = runnerauth.LifecycleReady
			post(replacement, http.StatusNoContent)
			replacement.Sequence++
			replacement.State = runnerauth.LifecycleDraining
			post(replacement, http.StatusNoContent)
		}
		beforeFullEviction, beforeFullEvictionHistory := read(67)
		for _, entry := range beforeFullEvictionHistory {
			if entry.Refusal == "" && entry.ProcessID != replacement.ProcessID {
				t.Fatalf("expected all 64 accepted slots to belong to %q, found %+v", replacement.ProcessID, entry)
			}
		}
		post(delayedReplay, http.StatusConflict)
		if current, afterHistory := read(67); current.LifecycleReport != beforeFullEviction.LifecycleReport || !current.LastTransitionAt.Equal(beforeFullEviction.LastTransitionAt) || !sameHistory(afterHistory, beforeFullEvictionHistory) {
			t.Fatalf("replayed evicted prior-process ready changed owner or history: current=%+v want=%+v history=%+v", current, beforeFullEviction, afterHistory)
		}
		retiredStartResponse := performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], first)
		requireNativeStatus(t, retiredStartResponse, http.StatusConflict)
		var retiredChallenge hubapi.Error
		if err := json.Unmarshal(retiredStartResponse.Body.Bytes(), &retiredChallenge); err != nil {
			t.Fatalf("decode retired start conflict: %v (%s)", err, retiredStartResponse.Body.String())
		}
		if retiredChallenge.Code == runnerauth.LifecycleStartGenerationChanged {
			t.Fatalf("retired process start received generation challenge: %+v", retiredChallenge)
		}
		retriedFirst := first
		retriedFirst.PreviousGeneration = 3
		if retiredChallenge.CurrentRevision > 0 {
			retriedFirst.PreviousGeneration = int64(retiredChallenge.CurrentRevision)
		}
		post(retriedFirst, http.StatusConflict)
		if current, afterHistory := read(67); current.LifecycleReport != beforeFullEviction.LifecycleReport || !current.LastTransitionAt.Equal(beforeFullEviction.LastTransitionAt) || !sameHistory(afterHistory, beforeFullEvictionHistory) {
			t.Fatalf("replayed evicted prior-process start changed owner or history: current=%+v want=%+v history=%+v", current, beforeFullEviction, afterHistory)
		}
	}
}

func TestPostgresLegacyRunnerOfferBudget(t *testing.T) {
	for _, mode := range []string{"runner hold", "organization hold", "follow Hub"} {
		t.Run(mode, func(t *testing.T) {
			version := "1.3.0"
			f := newReceiptFixtureAtVersion(t, &version, 2)
			service := New(Deps{Repository: f.service.Repository, Now: time.Now, Version: version})
			heartbeat, ok := f.service.Repository.(interface {
				WriteRunnerHeartbeat(context.Context, tracker.OrganizationID, string, string, func(context.Context, tenantstore.Writer) error) error
			})
			if !ok {
				t.Fatal("runner heartbeat owner unavailable")
			}
			admin := f.service.AdminKey(t)
			followHub := mode == "follow Hub"
			for index, binding := range f.bindings {
				path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/update"
				if mode == "runner hold" {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, path+"/target", admin.Token, runnerstore.UpdateTarget{Version: version}), http.StatusOK)
				}
				if mode == "organization hold" && index == 0 {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, "/api/v2/organizations/org_startup/runner-update/target", admin.Token, runnerstore.UpdateTarget{Version: version}), http.StatusOK)
				}
				now := time.Now().UTC().Truncate(time.Microsecond)
				var receipt *runnerauth.UpdateReceipt
				observe := func(build int) *runnerauth.UpdateRequest {
					t.Helper()
					now = now.Add(time.Microsecond)
					running := runnerauth.BuildEvidence{Version: version, Commit: strings.Repeat("a", 40), SHA256: fmt.Sprintf("%064x", build), Source: "release", OS: "linux", Architecture: "amd64", ObservedAt: now}
					observation := runnerauth.UpdateObservation{Protocol: 1, Service: "detent", Discovery: "unknown", Supported: true, Running: running, ObservedAt: now, Receipt: receipt}
					observation.Revision = observation.BuildRevision()
					if err := heartbeat.WriteRunnerHeartbeat(t.Context(), "org_startup", f.credentials[index].ID, binding.RunnerID, func(ctx context.Context, w tenantstore.Writer) error {
						identity, err := w.RunnerIdentity(ctx, binding.RunnerID)
						if err != nil {
							return err
						}
						return service.StoreObservation(ctx, w, identity, &observation, 2, version, running.OS, running.Architecture, now, true)
					}); err != nil {
						t.Fatal(err)
					}
					response := performHubAPIRequest(t, f.service, http.MethodGet, path, admin.Token, nil)
					requireNativeStatus(t, response, http.StatusOK)
					var view runnerauth.UpdateView
					if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
						t.Fatal(err)
					}
					if view.Lifecycle != nil || view.Observation == nil || view.Observation.Revision != observation.Revision {
						t.Fatalf("unexpected legacy observation: %+v", view)
					}
					if request := view.Desired; request != nil && (request.FollowHub != followHub || request.Version != version || request.ExpectedBuildRevision != observation.Revision || !request.Release || !request.FromRelease) {
						t.Fatalf("legacy request for build %d: %+v", build, request)
					}
					return view.Desired
				}
				var first runnerauth.UpdateRequest
				requests := make(map[string]bool)
				for build := range 8 {
					offer := observe(build)
					if offer == nil || requests[offer.ID] {
						t.Fatalf("expected a distinct offer for build %d, got %+v", build, offer)
					}
					requests[offer.ID] = true
					if build == 0 {
						first = *offer
					}
					receipt = &runnerauth.UpdateReceipt{Request: *offer, Status: "refused", FailureReason: "Running build changed", ObservedAt: now}
				}
				for build := 8; build < 11; build++ {
					if offer := observe(build); offer != nil {
						t.Fatalf("build %d received an offer beyond the per-runner budget: %+v", build, offer)
					}
				}
				if offer := observe(0); offer == nil || !offer.Matches(first) {
					t.Errorf("known build did not recover its original offer: %+v", offer)
				}
			}
		})
	}
	t.Run("rollback after failed upgrade", func(t *testing.T) {
		version := "1.4.0"
		clock := time.Now().UTC().Truncate(time.Microsecond)
		f := newReceiptFixtureWithClock(t, &version, 2, func() time.Time { return clock })
		clock = time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
		service := New(Deps{Repository: f.service.Repository, Now: func() time.Time { return clock }, Version: version})
		heartbeat, ok := f.service.Repository.(interface {
			WriteRunnerHeartbeat(context.Context, tracker.OrganizationID, string, string, func(context.Context, tenantstore.Writer) error) error
		})
		if !ok {
			t.Fatal("runner heartbeat owner unavailable")
		}
		admin := f.service.AdminKey(t)
		sendLegacyHeartbeat := func(supported bool) {
			t.Helper()
			clock = clock.Add(time.Second)
			running := runnerauth.BuildEvidence{
				Version: "1.2.3", Commit: strings.Repeat("a", 40), SHA256: strings.Repeat("1", 64),
				Source: "release", VerifiedRelease: true, OS: "linux", Architecture: "amd64", ObservedAt: clock,
			}
			observation := runnerauth.UpdateObservation{
				Protocol: 1, Service: "detent", Discovery: "unknown", Supported: supported, Running: running, ObservedAt: clock,
			}
			observation.Revision = observation.BuildRevision()
			if err := heartbeat.WriteRunnerHeartbeat(t.Context(), "org_startup", f.credentials[0].ID, f.bindings[0].RunnerID, func(ctx context.Context, w tenantstore.Writer) error {
				identity, err := w.RunnerIdentity(ctx, f.bindings[0].RunnerID)
				if err != nil {
					return err
				}
				return service.StoreObservation(ctx, w, identity, &observation, 2, running.Version, running.OS, running.Architecture, clock, true)
			}); err != nil {
				t.Fatal(err)
			}
		}
		sendLegacyHeartbeat(false)
		clock = clock.Add(time.Second)
		for i := range 3 {
			startLifecycle(t, f, 0, runnerauth.LifecycleReport{
				ProcessID:     fmt.Sprintf("rollback-%d", i),
				Sequence:      1,
				State:         runnerauth.LifecycleStarting,
				Version:       version,
				BuildRevision: strings.Repeat("b", 40),
			})
		}
		path0 := "/api/v2/organizations/org_startup/runners/" + f.bindings[0].RunnerID + "/update"
		readView := func() runnerauth.UpdateView {
			t.Helper()
			response := performHubAPIRequest(t, f.service, http.MethodGet, path0, admin.Token, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var view runnerauth.UpdateView
			if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			return view
		}
		failed := readView()
		if failed.Health != "needs_attention" || failed.Lifecycle == nil || failed.Lifecycle.State != runnerauth.LifecycleStartFailed || failed.Lifecycle.Version != version || failed.Lifecycle.ConsecutiveFailedStarts != 3 {
			t.Fatalf("failed upgrade view=%+v", failed)
		}
		clock = clock.Add(time.Second)
		if err := heartbeat.WriteRunnerHeartbeat(t.Context(), "org_startup", f.credentials[0].ID, f.bindings[0].RunnerID, func(ctx context.Context, w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(ctx, f.bindings[0].RunnerID)
			if err != nil {
				return err
			}
			identity.LastHeartbeatAt = clock
			if err := w.UpdateRunnerIdentity(ctx, identity); err != nil {
				return err
			}
			return w.HeartbeatMachine(ctx, leasestore.Machine{
				OrganizationID: identity.OrganizationID,
				ID:             string(identity.MachineID),
				Version:        "1.2.3",
			}, clock)
		}); err != nil {
			t.Fatal(err)
		}
		assertHealthyWithHistory := func(label string) {
			t.Helper()
			recovered := readView()
			if recovered.Desired != nil || recovered.Health != "active" || recovered.Lifecycle != nil || recovered.Observation == nil || recovered.Observation.Running.Version != "1.2.3" {
				t.Fatalf("%s view=%+v", label, recovered)
			}
			if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
				history, err := r.(runnerstore.LifecycleReader).RunnerLifecycleHistory(t.Context(), f.bindings[0].RunnerID, 100)
				if err != nil {
					return err
				}
				if len(history) != 3 || history[0].State != runnerauth.LifecycleStartFailed || history[0].Version != version || history[0].ConsecutiveFailedStarts != 3 {
					t.Fatalf("%s lost failed upgrade history: %+v", label, history)
				}
				records, err := r.(runnerstore.FleetReader).FleetRecords(t.Context(), 10)
				if err != nil {
					return err
				}
				for _, rec := range records {
					if rec.Identity.RunnerID != f.bindings[0].RunnerID {
						continue
					}
					fleetRunner := runnerauth.Runner{
						Health: "online", ConnectionHealth: "online",
						LastHeartbeatAt: clock, Update: rec.Update.Observation, Lifecycle: rec.Lifecycle,
					}
					fleetRunner.ApplyLifecycleForVersion(clock, "1.2.3")
					if fleetRunner.Health != "online" || fleetRunner.ConnectionHealth != "online" || fleetRunner.Lifecycle != nil {
						t.Fatalf("%s fleet rollback runner=%+v", label, fleetRunner)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		assertHealthyWithHistory("observation-free legacy rollback")
		sendLegacyHeartbeat(false)
		assertHealthyWithHistory("unsupported legacy rollback")
		sendLegacyHeartbeat(true)
		supportedView := readView()
		if supportedView.Desired == nil || !supportedView.Desired.FollowHub || supportedView.Desired.Version != version || supportedView.Health != "active" || supportedView.Lifecycle != nil {
			t.Fatalf("supported legacy rollback view=%+v", supportedView)
		}
	})
}

func TestPostgresRunnerTargetOffers(t *testing.T) {
	for _, scope := range []string{"runner", "organization"} {
		t.Run(scope, func(t *testing.T) {
			hubVersion := "1.3.0"
			f := newReceiptFixtureAtVersion(t, &hubVersion, 2)
			heartbeat, ok := f.service.Repository.(interface {
				WriteRunnerHeartbeat(context.Context, tracker.OrganizationID, string, string, func(context.Context, tenantstore.Writer) error) error
			})
			if !ok {
				t.Fatal("runner heartbeat owner unavailable")
			}
			admin := f.service.AdminKey(t)
			now := time.Now().UTC().Truncate(time.Microsecond)
			build := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), SHA256: strings.Repeat("b", 64), Source: "release", VerifiedRelease: true, OS: "linux", Architecture: "amd64", ObservedAt: now}
			observe := func(index int, running runnerauth.BuildEvidence) string {
				t.Helper()
				observation := runnerauth.UpdateObservation{Protocol: 1, Service: "detent", Discovery: "unknown", Running: running, ObservedAt: now, ReceivedAt: now}
				observation.Revision = observation.BuildRevision()
				if err := heartbeat.WriteRunnerHeartbeat(t.Context(), "org_startup", f.credentials[index].ID, f.bindings[index].RunnerID, func(ctx context.Context, w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(ctx, f.bindings[index].RunnerID)
					if err != nil {
						return err
					}
					service := New(Deps{Repository: f.service.Repository, Now: time.Now, Version: hubVersion})
					return service.StoreObservation(ctx, w, identity, &observation, 2, running.Version, running.OS, running.Architecture, time.Now().UTC(), true)
				}); err != nil {
					t.Fatal(err)
				}
				return observation.Revision
			}
			report := func(index int, body any, status int) {
				t.Helper()
				if start, ok := body.(runnerauth.LifecycleReport); ok && start.State == runnerauth.LifecycleStarting && status == http.StatusNoContent {
					startLifecycle(t, f, index, start)
					return
				}
				path := "/api/v2/organizations/org_startup/runners/" + f.bindings[index].RunnerID + "/lifecycle"
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], body), status)
			}
			read := func(index int) runnerauth.UpdateView {
				t.Helper()
				response := performHubAPIRequest(t, f.service, http.MethodGet, "/api/v2/organizations/org_startup/runners/"+f.bindings[index].RunnerID+"/update", admin.Token, nil)
				requireNativeStatus(t, response, http.StatusOK)
				var view runnerauth.UpdateView
				if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
					t.Fatal(err)
				}
				return view
			}
			peerFleet := func() runnerstore.UpdateState {
				t.Helper()
				var update runnerstore.UpdateState
				err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					records, err := r.(runnerstore.FleetReader).FleetRecords(t.Context(), 10)
					if err != nil {
						return err
					}
					for _, rec := range records {
						if rec.Identity.RunnerID == f.bindings[1].RunnerID {
							update = rec.Update
							return nil
						}
					}
					return corestore.ErrNotFound
				})
				if err != nil {
					t.Fatal(err)
				}
				return update
			}
			baseTarget := "/api/v2/organizations/org_startup/runner-update/target"
			targetPath := baseTarget
			if scope == "runner" {
				targetPath = "/api/v2/organizations/org_startup/runners/" + f.bindings[1].RunnerID + "/update/target"
			}
			setTarget := func(path, version string, rev int64) {
				t.Helper()
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, path, admin.Token, runnerstore.UpdateTarget{Version: version, Revision: rev}), http.StatusOK)
			}

			peer := runnerauth.LifecycleReport{ProcessID: "peer", Sequence: 1, State: runnerauth.LifecycleStarting, Version: build.Version, BuildRevision: build.Commit}
			report(1, peer, http.StatusNoContent)
			peer.Sequence, peer.State = 2, runnerauth.LifecycleReady
			report(1, peer, http.StatusNoContent)
			observe(1, build)
			initialOffer := read(1).Desired
			if initialOffer == nil || initialOffer.Version != "1.3.0" {
				t.Fatalf("initial offer=%+v", initialOffer)
			}
			peer.Sequence, peer.State, peer.TargetVersion = 3, runnerauth.LifecycleDraining, "1.3.0"
			report(1, lifecycleUpdateCommand{peer, initialOffer.ID}, http.StatusNoContent)
			hubVersion = build.Version
			peer.Sequence, peer.State = 4, runnerauth.LifecycleUpdating
			report(1, lifecycleUpdateCommand{peer, initialOffer.ID}, http.StatusConflict)
			if view := read(1); view.Desired != nil || view.TargetVersion != build.Version || view.Lifecycle == nil || view.Lifecycle.State != runnerauth.LifecycleDraining {
				t.Fatalf("withdrawn offer during drain: %+v", view)
			}
			observe(1, build)
			if fleet := peerFleet(); fleet.Desired != nil {
				t.Fatalf("reconciliation kept the withdrawn offer: %+v", fleet)
			}
			hubVersion = "1.3.0"
			observe(1, build)
			peer.Sequence++
			activation := lifecycleUpdateCommand{peer, initialOffer.ID}
			report(1, activation, http.StatusNoContent)
			accepted := read(1).Lifecycle
			if accepted == nil || accepted.LifecycleReport != peer {
				t.Fatalf("activation did not become current: %+v", accepted)
			}
			report(1, activation, http.StatusNoContent)
			hubVersion = build.Version
			report(1, activation, http.StatusConflict)
			report(1, activation, http.StatusConflict)
			if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
				owner := r.(runnerstore.LifecycleReader)
				id := f.bindings[1].RunnerID
				current, err := owner.RunnerLifecycle(t.Context(), id)
				if err != nil {
					return err
				}
				history, err := owner.RunnerLifecycleHistory(t.Context(), id, 2)
				if err != nil {
					return err
				}
				if current == nil || *current != *accepted || len(history) != 2 ||
					history[0].LifecycleReport != peer || history[0].Refusal != runnerstore.LifecycleUpdateNotOffered ||
					history[1].LifecycleReport != peer || history[1].Refusal != "" || history[1].RolloutRequestID != initialOffer.ID {
					t.Errorf("activation refusal changed the owner or acceptance: current=%+v history=%+v", current, history)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			hubVersion = "1.3.0"
			peer.Sequence, peer.State, peer.TargetVersion = 6, runnerauth.LifecycleReady, ""
			report(1, peer, http.StatusNoContent)
			changedBuild := build
			changedBuild.SHA256 = strings.Repeat("c", 64)
			changedRevision := observe(1, changedBuild)
			changedOffer := read(1).Desired
			if changedOffer == nil || changedOffer.ID == initialOffer.ID || changedOffer.ExpectedBuildRevision != changedRevision {
				t.Fatalf("offer for changed build=%+v", changedOffer)
			}
			observe(1, build)
			if offer := read(1).Desired; offer == nil || !offer.Matches(*initialOffer) {
				t.Errorf("returning to the original build did not reuse its offer: %+v", offer)
			}
			observe(1, changedBuild)
			if offer := read(1).Desired; offer == nil || !offer.Matches(*changedOffer) {
				t.Errorf("returning to the changed build did not reuse its offer: %+v", offer)
			}
			if scope == "runner" {
				for i := range 7 {
					otherBuild := build
					otherBuild.SHA256 = fmt.Sprintf("%064x", i)
					revision := observe(1, otherBuild)
					offer := read(1).Desired
					if i < 6 && (offer == nil || offer.ExpectedBuildRevision != revision) || i == 6 && offer != nil {
						t.Errorf("offer for additional build %d: %+v", i, offer)
					}
				}
				if fleet := peerFleet(); fleet.Desired != nil {
					t.Errorf("fleet returned a stale build offer at capacity: %+v", fleet)
				}
				peer.Sequence, peer.State, peer.TargetVersion = 7, runnerauth.LifecycleUpdating, "1.3.0"
				report(1, lifecycleUpdateCommand{peer, changedOffer.ID}, http.StatusConflict)
			}
			observe(1, build)
			if offer := read(1).Desired; offer == nil || !offer.Matches(*initialOffer) {
				t.Errorf("known build lost its offer at capacity: %+v", offer)
			}
			starts := func(index int, prefix string) runnerauth.LifecycleReport {
				t.Helper()
				var startup runnerauth.LifecycleReport
				for i := range 3 {
					startup = runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("%s-%d", prefix, i), Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.3.0", BuildRevision: "new-revision"}
					report(index, startup, http.StatusNoContent)
				}
				failed := read(index)
				if failed.Health == "online" || failed.Lifecycle == nil || failed.Lifecycle.State != runnerauth.LifecycleStartFailed || failed.Lifecycle.ConsecutiveFailedStarts != 3 || failed.Lifecycle.Version != "1.3.0" {
					t.Fatalf("failed runner=%+v", failed)
				}
				return startup
			}
			starts(0, "unoffered")
			if view := read(1); view.Desired == nil || peerFleet().Desired == nil {
				t.Fatal("unoffered starts suppressed peer update")
			}

			start := runnerauth.LifecycleReport{ProcessID: "before-update", Sequence: 1, State: runnerauth.LifecycleStarting, Version: build.Version, BuildRevision: build.Commit}
			report(0, start, http.StatusNoContent)
			start.Sequence, start.State = 2, runnerauth.LifecycleReady
			report(0, start, http.StatusNoContent)
			observe(0, build)
			offer := read(0).Desired
			if offer == nil || offer.Version != "1.3.0" {
				t.Fatalf("rollout offer=%+v", offer)
			}
			start.Sequence, start.State, start.TargetVersion = 3, runnerauth.LifecycleUpdating, "1.3.0"
			report(0, lifecycleUpdateCommand{start, offer.ID}, http.StatusNoContent)
			start.Sequence, start.State, start.Reason = 4, runnerauth.LifecycleShuttingDown, "update"
			report(0, start, http.StatusNoContent)

			peer.Sequence, peer.State, peer.TargetVersion = 8, runnerauth.LifecycleDraining, "1.3.0"
			report(1, lifecycleUpdateCommand{peer, initialOffer.ID}, http.StatusNoContent)
			activationAfterPause := peer
			activationAfterPause.Sequence, activationAfterPause.State = 9, runnerauth.LifecycleUpdating
			if scope == "runner" {
				report(1, lifecycleUpdateCommand{activationAfterPause, initialOffer.ID}, http.StatusNoContent)
				peer = activationAfterPause
			}
			authorizedFailure := starts(0, "after-update")
			path := "/api/v2/organizations/org_startup/runners/" + f.bindings[0].RunnerID + "/lifecycle"
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[1], authorizedFailure), http.StatusUnauthorized)
			if own, peer := read(0), read(1); own.Desired != nil || peer.Desired != nil || peerFleet().Desired != nil {
				t.Fatalf("failed rollout left an offer active: own=%+v peer=%+v", own.Desired, peer.Desired)
			}
			if scope == "organization" {
				unofferedBuild := build
				unofferedBuild.SHA256 = strings.Repeat("f", 64)
				observe(1, unofferedBuild)
				if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
					state, err := r.RunnerUpdateState(t.Context(), f.bindings[1].RunnerID)
					if err == nil && state.Desired != nil {
						t.Errorf("created an offer for a new build during the pause: %+v", state.Desired)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				observe(1, build)
			}
			report(1, lifecycleUpdateCommand{activationAfterPause, initialOffer.ID}, http.StatusConflict)
			report(1, lifecycleUpdateCommand{activationAfterPause, initialOffer.ID}, http.StatusConflict)
			if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
				owner := r.(runnerstore.LifecycleReader)
				current, err := owner.RunnerLifecycle(t.Context(), f.bindings[1].RunnerID)
				if err != nil {
					return err
				}
				history, err := owner.RunnerLifecycleHistory(t.Context(), f.bindings[1].RunnerID, 100)
				if err != nil {
					return err
				}
				if current.LifecycleReport != peer || len(history) < 2 || history[0].LifecycleReport != activationAfterPause ||
					history[0].Refusal != runnerstore.LifecycleUpdateNotOffered || history[1].LifecycleReport != peer || history[1].Refusal != "" {
					t.Fatalf("paused activation changed the owner or duplicated the refusal: current=%+v history=%+v", current, history)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			seedMonotonicRequest(t, f, 1, runnerauth.UpdateRequest{ID: "urgent", RequestedAt: now, Service: "detent", Version: "1.3.0", Release: true, Urgent: true})
			if view := read(1); view.Desired != nil {
				t.Fatalf("urgent offer bypassed failed rollout: %+v", view.Desired)
			}
			if fleet := peerFleet(); fleet.Desired != nil || fleet.UrgentAllowed {
				t.Fatalf("fleet view bypassed failed rollout: %+v", fleet)
			}
			shutdown := authorizedFailure
			shutdown.Sequence, shutdown.State, shutdown.Reason = 2, runnerauth.LifecycleShuttingDown, "signal"
			report(0, shutdown, http.StatusNoContent)
			if view := read(1); view.Desired != nil {
				t.Errorf("shutdown cleared the failed rollout pause: %+v", view.Desired)
			}
			if fleet := peerFleet(); fleet.Desired != nil || fleet.UrgentAllowed {
				t.Errorf("shutdown cleared the failed rollout pause in fleet: %+v", fleet)
			}
			reverted := runnerauth.LifecycleReport{ProcessID: "reverted", Sequence: 1, State: runnerauth.LifecycleStarting, Version: build.Version, BuildRevision: build.Commit}
			report(0, reverted, http.StatusNoContent)
			reverted.Sequence, reverted.State = 2, runnerauth.LifecycleReady
			report(0, reverted, http.StatusNoContent)
			if view := read(1); view.Desired != nil {
				t.Errorf("ready on another release cleared the failed rollout pause: %+v", view.Desired)
			}

			var organizationRevision int64
			if scope == "organization" {
				setTarget(baseTarget, "", 0)
				organizationRevision = 1
			} else {
				recovery := authorizedFailure
				recovery.ProcessID = "recovered"
				report(0, recovery, http.StatusNoContent)
				recovery.Sequence, recovery.State = 2, runnerauth.LifecycleReady
				report(0, recovery, http.StatusNoContent)
				report(0, recovery, http.StatusNoContent)
				observe(1, build)
			}
			if view := read(1); view.Desired == nil || view.Desired.Version != "1.3.0" {
				t.Fatalf("peer offer did not resume: %+v", view.Desired)
			}
			if fleet := peerFleet(); (fleet.Desired == nil) != (scope == "organization") || !fleet.UrgentAllowed {
				t.Fatalf("fleet offer revisions and urgent policy after recovery: %+v", fleet)
			}

			build.Version = "1.3.0"
			healthy := runnerauth.LifecycleReport{ProcessID: "healthy", Sequence: 1, State: runnerauth.LifecycleStarting, Version: build.Version, BuildRevision: build.Commit}
			report(1, healthy, http.StatusNoContent)
			healthy.Sequence, healthy.State = 2, runnerauth.LifecycleReady
			report(1, healthy, http.StatusNoContent)
			var revision int64
			if scope == "organization" {
				revision = organizationRevision
			}
			setTarget(targetPath, "1.2.4", revision)
			currentBuild := observe(1, build)
			view := read(1)
			if view.Desired == nil || view.Desired.Version != "1.2.4" || view.Desired.FollowHub || view.TargetVersion != "1.2.4" || !view.TargetHeld {
				t.Fatalf("held offer=%+v", view)
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, targetPath, f.tokens[1], runnerstore.UpdateTarget{Version: "1.3.0", Revision: revision + 1}), http.StatusForbidden)
			healthy.Sequence, healthy.State, healthy.TargetVersion = 3, runnerauth.LifecycleDraining, "1.2.4"
			report(1, lifecycleUpdateCommand{healthy, view.Desired.ID}, http.StatusNoContent)

			setTarget(targetPath, "", revision+1)
			observe(1, build)
			if cleared := read(1); cleared.Desired != nil || cleared.TargetHeld {
				t.Fatalf("cleared hold still offered: %+v", cleared)
			}
			if fleet := peerFleet(); fleet.Desired != nil || fleet.TargetHeld {
				t.Fatalf("cleared hold still in fleet view: %+v", fleet)
			}
			healthy.Sequence, healthy.State = 4, runnerauth.LifecycleUpdating
			refused := lifecycleUpdateCommand{healthy, view.Desired.ID}
			report(1, refused, http.StatusConflict)
			report(1, refused, http.StatusConflict)

			setTarget(targetPath, "1.2.4", revision+2)
			observe(1, build)
			newOffer := read(1).Desired
			if newOffer == nil || newOffer.ID == view.Desired.ID || newOffer.ExpectedBuildRevision != currentBuild {
				t.Fatalf("reinstated hold reused obsolete offer: %+v", newOffer)
			}
			healthy.Sequence++
			report(1, lifecycleUpdateCommand{healthy, view.Desired.ID}, http.StatusConflict)
			healthy.Sequence++
			report(1, lifecycleUpdateCommand{healthy, newOffer.ID}, http.StatusNoContent)
			setTarget(targetPath, "", revision+3)
			healthy.Sequence, healthy.State, healthy.Reason = 7, runnerauth.LifecycleShuttingDown, "update"
			report(1, healthy, http.StatusNoContent)
			if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
				owner := r.(runnerstore.LifecycleReader)
				current, err := owner.RunnerLifecycle(t.Context(), f.bindings[1].RunnerID)
				if err != nil {
					return err
				}
				history, err := owner.RunnerLifecycleHistory(t.Context(), f.bindings[1].RunnerID, 100)
				if err != nil {
					return err
				}
				if current == nil || current.LifecycleReport != healthy || len(history) < 4 ||
					history[0].RolloutRequestID != newOffer.ID || history[1].RolloutRequestID != newOffer.ID ||
					history[2].Refusal != runnerstore.LifecycleUpdateNotOffered || history[3].Refusal != runnerstore.LifecycleUpdateNotOffered {
					t.Fatalf("activation history: current=%+v history=%+v", current, history)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresRunnerStartDeadline(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	f := newReceiptFixtureWithClock(t, new(string), 2, func() time.Time { return clock })
	clock = time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	service := New(Deps{Repository: f.service.Repository, Now: func() time.Time { return clock }})
	var deadline time.Time
	buildRevision := strings.Repeat("a", 40)
	for index, binding := range f.bindings {
		if index > 0 {
			clock = clock.Add(time.Millisecond)
		}
		report := runnerauth.LifecycleReport{ProcessID: fmt.Sprintf("deadline-%d", index), Sequence: 1, State: runnerauth.LifecycleStarting, Version: "1.2.3", BuildRevision: buildRevision}
		path := "/api/v2/organizations/org_startup/runners/" + binding.RunnerID + "/lifecycle"
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], report), http.StatusNoContent)
		report.Sequence++
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[index], report), http.StatusConflict)
		if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
			current, err := r.(runnerstore.LifecycleReader).RunnerLifecycle(t.Context(), binding.RunnerID)
			if err != nil {
				return err
			}
			if index == 0 {
				deadline = current.LastTransitionAt.Add(runnerauth.RunnerReadyTimeout)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if used, err := service.ExpireStarts(t.Context(), "org_startup", deadline.Add(-time.Microsecond), 1); err != nil || used != 0 {
		t.Fatalf("before deadline used=%d error=%v", used, err)
	}
	if used, err := service.ExpireStarts(t.Context(), "org_startup", deadline, 1); err != nil || used != 1 {
		t.Fatalf("at deadline used=%d error=%v", used, err)
	}
	if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
		owner := r.(runnerstore.LifecycleReader)
		failed, err := owner.RunnerLifecycle(t.Context(), f.bindings[0].RunnerID)
		if err != nil {
			return err
		}
		if failed.State != runnerauth.LifecycleStartFailed || failed.ErrorCode != "ready_timeout" || failed.ConsecutiveFailedStarts != 1 {
			t.Fatalf("deadline state=%+v", failed)
		}
		other, err := owner.RunnerLifecycle(t.Context(), f.bindings[1].RunnerID)
		if err != nil {
			return err
		}
		if other.State != runnerauth.LifecycleStarting {
			t.Fatalf("budget expired another start: %+v", other)
		}
		history, err := owner.RunnerLifecycleHistory(t.Context(), f.bindings[0].RunnerID, 100)
		if err != nil {
			return err
		}
		if len(history) != 3 || history[0].State != runnerauth.LifecycleStartFailed || history[1].Refusal != runnerstore.LifecycleInvalidTransition {
			t.Fatalf("deadline history=%+v", history)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clock = deadline.Add(time.Second)
	lateReady := runnerauth.LifecycleReport{ProcessID: "deadline-1", Sequence: 3, State: runnerauth.LifecycleReady, Version: "1.2.3", BuildRevision: buildRevision}
	path1 := "/api/v2/organizations/org_startup/runners/" + f.bindings[1].RunnerID + "/lifecycle"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path1, f.tokens[1], lateReady), http.StatusNoContent)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path1, f.tokens[1], lateReady), http.StatusNoContent)
	if used, err := service.ExpireStarts(t.Context(), "org_startup", clock.Add(runnerauth.RunnerReadyTimeout), 10); err != nil || used != 0 {
		t.Fatalf("expire after late ready used=%d error=%v", used, err)
	}
	if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
		owner := r.(runnerstore.LifecycleReader)
		current, err := owner.RunnerLifecycle(t.Context(), f.bindings[1].RunnerID)
		if err != nil {
			return err
		}
		if current.State != runnerauth.LifecycleReady || current.Sequence != 3 || current.ConsecutiveFailedStarts != 0 {
			t.Fatalf("late ready state=%+v", current)
		}
		history, err := owner.RunnerLifecycleHistory(t.Context(), f.bindings[1].RunnerID, 100)
		if err != nil {
			return err
		}
		if len(history) != 4 ||
			history[0].State != runnerauth.LifecycleReady || history[0].Sequence != 3 || history[0].Refusal != "" ||
			history[1].State != runnerauth.LifecycleStartFailed || history[1].ErrorCode != "ready_timeout" || history[1].ConsecutiveFailedStarts != 1 || history[1].Refusal != "" ||
			history[2].Refusal != runnerstore.LifecycleInvalidTransition ||
			history[3].State != runnerauth.LifecycleStarting {
			t.Fatalf("late ready history=%+v", history)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report := runnerauth.LifecycleReport{ProcessID: "deadline-0", Sequence: 3, State: runnerauth.LifecycleReady, Version: "1.2.3", BuildRevision: buildRevision}
	path0 := "/api/v2/organizations/org_startup/runners/" + f.bindings[0].RunnerID + "/lifecycle"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path0, f.tokens[0], report), http.StatusNoContent)

	now := clock
	build := runnerauth.BuildEvidence{Version: report.Version, Commit: report.BuildRevision, SHA256: strings.Repeat("b", 64), Source: "release", VerifiedRelease: true, OS: "linux", Architecture: "amd64", ObservedAt: now}
	observation := runnerauth.UpdateObservation{Protocol: 1, Service: "detent", Discovery: "unknown", Running: build, ObservedAt: now, ReceivedAt: now}
	observation.Revision = observation.BuildRevision()
	if err := f.service.Repository.WriteTenant(t.Context(), "org_startup", corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), f.bindings[0].RunnerID, &observation)
	}); err != nil {
		t.Fatal(err)
	}
	seedMonotonicRequest(t, f, 0, runnerauth.UpdateRequest{ID: "deferred_update", RequestedAt: now, Service: "detent", Version: "1.2.4", Release: true, ExpectedBuildRevision: observation.Revision})
	report.Sequence, report.State, report.TargetVersion = 4, runnerauth.LifecycleUpdating, "1.2.4"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path0, f.tokens[0], lifecycleUpdateCommand{report, "deferred_update"}), http.StatusNoContent)
	report.Sequence, report.State, report.Reason = 5, runnerauth.LifecycleShuttingDown, "update"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path0, f.tokens[0], report), http.StatusNoContent)
	report.Sequence, report.State, report.Reason, report.TargetVersion = 6, runnerauth.LifecycleReady, "", ""
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path0, f.tokens[0], report), http.StatusNoContent)
	if used, err := service.ExpireStarts(t.Context(), "org_startup", clock.Add(2*runnerauth.RunnerReadyTimeout), 10); err != nil {
		t.Fatalf("expire after deferred restart: used=%d error=%v", used, err)
	}
	if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
		current, err := r.(runnerstore.LifecycleReader).RunnerLifecycle(t.Context(), f.bindings[0].RunnerID)
		if err != nil {
			return err
		}
		if current.State != runnerauth.LifecycleReady {
			t.Fatalf("deferred restart expired to %s instead of staying ready", current.State)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report.Sequence, report.State, report.Reason, report.TargetVersion = 7, runnerauth.LifecycleShuttingDown, "update", "1.2.4"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path0, f.tokens[0], report), http.StatusNoContent)
}

func TestPostgresRunnerSameVersionUrgentSupersedesRoutineDrain(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	f := newReceiptFixtureWithClock(t, new(string), 2, func() time.Time { return clock })
	buildRevision := strings.Repeat("a", 40)
	path := "/api/v2/organizations/org_startup/runners/" + f.bindings[0].RunnerID + "/lifecycle"
	report := runnerauth.LifecycleReport{
		ProcessID:     "urgent-supersede-0",
		Sequence:      1,
		State:         runnerauth.LifecycleStarting,
		Version:       "1.2.3",
		BuildRevision: buildRevision,
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[0], report), http.StatusNoContent)
	report.Sequence, report.State = 2, runnerauth.LifecycleReady
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[0], report), http.StatusNoContent)

	build := runnerauth.BuildEvidence{
		Version:         report.Version,
		Commit:          report.BuildRevision,
		SHA256:          strings.Repeat("b", 64),
		Source:          "release",
		VerifiedRelease: true,
		OS:              "linux",
		Architecture:    "amd64",
		ObservedAt:      clock,
	}
	observation := runnerauth.UpdateObservation{
		Protocol:   1,
		Service:    "detent",
		Discovery:  "unknown",
		Running:    build,
		ObservedAt: clock,
		ReceivedAt: clock,
	}
	observation.Revision = observation.BuildRevision()
	if err := f.service.Repository.WriteTenant(t.Context(), "org_startup", corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerUpdateObservation(t.Context(), f.bindings[0].RunnerID, &observation)
	}); err != nil {
		t.Fatal(err)
	}
	routineReq := runnerauth.UpdateRequest{
		ID:                    "routine_124",
		RequestedAt:           clock,
		Service:               "detent",
		Version:               "1.2.4",
		Release:               true,
		FromRelease:           true,
		ExpectedBuildRevision: observation.Revision,
	}
	seedMonotonicRequest(t, f, 0, routineReq)

	report.Sequence, report.State, report.TargetVersion = 3, runnerauth.LifecycleDraining, "1.2.4"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[0], lifecycleUpdateCommand{report, routineReq.ID}), http.StatusNoContent)

	urgentReq := runnerauth.UpdateRequest{
		ID:          "urgent_124",
		RequestedAt: clock.Add(time.Second),
		Service:     "detent",
		Version:     "1.2.4",
		Release:     true,
		FromRelease: true,
		Urgent:      true,
	}
	seedMonotonicRequest(t, f, 0, urgentReq)

	var routed runnerauth.Runner
	if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
		state, err := r.RunnerUpdateState(t.Context(), f.bindings[0].RunnerID)
		if err != nil {
			return err
		}
		urgent, err := r.RunnerUrgentUpdate(t.Context())
		if err != nil {
			return err
		}
		routed = runnerauth.Runner{Binding: f.bindings[0], Update: state.Observation}
		return ApplyAvailableRouting(t.Context(), r, &routed, state, urgent, report.Version, "1.2.4")
	}); err != nil {
		t.Fatal(err)
	}
	if routed.UpdateRequest == nil || !routed.UpdateRequest.Matches(urgentReq) {
		t.Fatalf("routed UpdateRequest = %+v, want %+v", routed.UpdateRequest, urgentReq)
	}

	report.Sequence, report.State, report.TargetVersion = 4, runnerauth.LifecycleDraining, "1.2.4"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[0], lifecycleUpdateCommand{report, urgentReq.ID}), http.StatusNoContent)
	report.Sequence, report.State, report.TargetVersion = 5, runnerauth.LifecycleUpdating, "1.2.4"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.tokens[0], lifecycleUpdateCommand{report, urgentReq.ID}), http.StatusNoContent)

	if err := f.service.Repository.ReadTenant(t.Context(), "org_startup", corestore.Serving, func(r tenantstore.Reader) error {
		current, err := r.(runnerstore.LifecycleReader).RunnerLifecycleRecord(t.Context(), f.bindings[0].RunnerID)
		if err != nil {
			return err
		}
		if current.State != runnerauth.LifecycleUpdating || current.RolloutRequestID != urgentReq.ID || current.TargetVersion != "1.2.4" {
			t.Fatalf("lifecycle after same-version urgent takeover = %+v", current)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
