package runnerfleet_test

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerProjectObservationSupersedesUnreportedAndStaleDiagnostics(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	base := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	for _, org := range []tracker.OrganizationID{"org_diag_first", "org_diag_second"} {
		pgstoretest.SeedLeaseFamily(t, repository, org)
		pgstoretest.SeedTenantAccess(t, repository, org)
		pgstoretest.SeedRunnerIdentity(t, repository, org, "runner_a", "machine_a", base, true)
		pgstoretest.SeedRunnerIdentity(t, repository, org, "runner_b", "machine_b", base, true)

		projectID := tracker.ProjectID("prj_1")
		storeObservation := func(runnerID string, view runnerauth.ProjectConfiguration, receivedAt time.Time) {
			t.Helper()
			scope := hubscope.NativeScope{
				Organization: org,
				Project:      projectID,
				Credential:   hubapi.APICredential{Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runnerID}}},
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return runnerfleet.StoreRunnerProjectObservationTenant(
					t.Context(),
					projectops.PruneExpiredProjectDiagnostics,
					projectops.ProjectConfigurationDigest,
					scope,
					view,
					receivedAt,
					w,
				)
			}); err != nil {
				t.Fatalf("store observation for %s/%s: %v", org, runnerID, err)
			}
		}
		readObservation := func(runnerID string) runnerstore.ProjectObservation {
			t.Helper()
			var obs runnerstore.ProjectObservation
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				obs, _, err = r.RunnerProjectObservation(t.Context(), runnerID, projectID, "")
				return err
			}); err != nil {
				t.Fatalf("read observation for %s/%s: %v", org, runnerID, err)
			}
			return obs
		}

		// Runner A first reports without diagnostics (older_runner_or_unreported), then publishes fresh diagnostics.
		unreported := runnerauth.ProjectConfiguration{
			ProjectID:  string(projectID),
			Authority:  "hub_configuration",
			ObservedAt: base,
		}
		storeObservation("runner_a", unreported, base)
		if obs := readObservation("runner_a"); obs.Diagnostics != nil {
			t.Fatalf("expected nil diagnostics before publish, got %+v", obs.Diagnostics)
		}

		freshAt := base.Add(time.Minute)
		freshView := runnerauth.ProjectConfiguration{
			ProjectID:  string(projectID),
			Authority:  "hub_configuration",
			ObservedAt: freshAt,
			Diagnostics: &runnerauth.ProjectDiagnostics{
				ObservedAt:        freshAt,
				RuntimeObservedAt: freshAt,
				Source:            "runner_runtime_and_durable_attempt_owners",
				RunningBuild: &runnerauth.BuildEvidence{
					Version:      "v0.224.0",
					Commit:       "abcdef123456",
					Source:       "release",
					OS:           "linux",
					Architecture: "amd64",
					ObservedAt:   freshAt,
				},
				Records:     []runnerauth.DiagnosticAttempt{},
				Admissions:  []runnerauth.DiagnosticAdmission{},
				Counts:      map[string]int{"running": 0, "distinct_records": 0},
				Unavailable: map[string]string{},
			},
		}
		storeObservation("runner_a", freshView, freshAt)
		obsA := readObservation("runner_a")
		if obsA.Diagnostics == nil || !obsA.Diagnostics.ObservedAt.Equal(freshAt) {
			t.Fatalf("runner_a diagnostics not updated: %+v", obsA.Diagnostics)
		}
		if obsA.Diagnostics.RunningBuild == nil || obsA.Diagnostics.RunningBuild.Version != "v0.224.0" {
			t.Fatalf("runner_a running build missing: %+v", obsA.Diagnostics.RunningBuild)
		}

		// Runner B has a stale snapshot from 30 days ago, then publishes fresh diagnostics.
		staleAt := base.Add(-30 * 24 * time.Hour)
		staleView := runnerauth.ProjectConfiguration{
			ProjectID:  string(projectID),
			Authority:  "hub_configuration",
			ObservedAt: staleAt,
			Diagnostics: &runnerauth.ProjectDiagnostics{
				ObservedAt:  staleAt,
				Source:      "runner_runtime_and_durable_attempt_owners",
				Records:     []runnerauth.DiagnosticAttempt{},
				Admissions:  []runnerauth.DiagnosticAdmission{},
				Counts:      map[string]int{"running": 0},
				Unavailable: map[string]string{},
			},
		}
		storeObservation("runner_b", staleView, staleAt)
		storeObservation("runner_b", freshView, freshAt)
		obsB := readObservation("runner_b")
		if obsB.Diagnostics == nil || !obsB.Diagnostics.ObservedAt.Equal(freshAt) {
			t.Fatalf("runner_b stale diagnostics not superseded: %+v", obsB.Diagnostics)
		}
	}
}
