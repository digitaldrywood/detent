package postgres_test

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestUpsertProviderOutagePreservesConcurrentProbeClaim(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1})
	ctx := t.Context()
	org := tracker.OrganizationID("org_outage_race")
	pgstoretest.SeedTenantAccess(t, repository, org)

	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	scope := providercapacity.OutageScope{
		BackendID:   "codex-primary",
		BackendKind: "codex",
		Provider:    "openai",
	}

	seed := providercapacity.Outage{
		Scope:          scope,
		Kind:           "http_503",
		Reason:         "provider unavailable",
		Trigger:        "worker_failure",
		DetectedAt:     baseTime.Add(-2 * time.Minute),
		LastObservedAt: baseTime.Add(-2 * time.Minute),
		ResumeAt:       baseTime.Add(-1 * time.Minute),
		NextProbeAt:    baseTime.Add(-1 * time.Minute),
		UpdatedAt:      baseTime.Add(-2 * time.Minute),
	}
	if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.UpsertProviderOutage(ctx, seed)
		return err
	}); err != nil {
		t.Fatalf("seed provider outage: %v", err)
	}

	claimAt := baseTime
	claimExpiresAt := baseTime.Add(10 * time.Minute)
	cases := []struct {
		name   string
		mutate func(existing providercapacity.Outage) providercapacity.Outage
	}{
		{
			name: "ordinary_report_after_stale_read",
			mutate: func(existing providercapacity.Outage) providercapacity.Outage {
				existing.Reason = "provider unavailable again"
				existing.LastObservedAt = baseTime.Add(5 * time.Second)
				existing.ResumeAt = baseTime.Add(2 * time.Minute)
				existing.NextProbeAt = baseTime.Add(2 * time.Minute)
				existing.ProbeIssueID = ""
				existing.ProbeRunnerID = ""
				existing.ProbeLeaseID = ""
				existing.ProbeFencingToken = 0
				existing.ProbeClaimedAt = time.Time{}
				existing.ProbeExpiresAt = time.Time{}
				existing.UpdatedAt = baseTime.Add(5 * time.Second)
				return existing
			},
		},
		{
			name: "status_observation_after_stale_read",
			mutate: func(existing providercapacity.Outage) providercapacity.Outage {
				existing.LastProbeAt = baseTime.Add(5 * time.Second)
				existing.NextProbeAt = baseTime.Add(time.Minute)
				existing.ProbeAttempts++
				existing.LastProbeResult = "status_exhausted"
				existing.LastProbeDetail = "still unavailable"
				existing.ProbeIssueID = ""
				existing.ProbeRunnerID = ""
				existing.ProbeLeaseID = ""
				existing.ProbeFencingToken = 0
				existing.ProbeClaimedAt = time.Time{}
				existing.ProbeExpiresAt = time.Time{}
				existing.UpdatedAt = baseTime.Add(5 * time.Second)
				return existing
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				if _, _, err := w.DeleteProviderOutage(ctx, scope); err != nil {
					return err
				}
				_, err := w.UpsertProviderOutage(ctx, seed)
				return err
			}); err != nil {
				t.Fatalf("reset provider outage: %v", err)
			}

			aRead := make(chan struct{})
			bCommitted := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-bCommitted:
				default:
					close(bCommitted)
				}
			})

			type txResult struct {
				outage providercapacity.Outage
				err    error
			}
			aDone := make(chan txResult, 1)
			go func() {
				var saved providercapacity.Outage
				err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					existing, found, err := w.MatchingProviderOutage(ctx, scope)
					if err != nil {
						return err
					}
					if !found {
						t.Errorf("tx A did not find seeded outage")
						return nil
					}
					close(aRead)
					<-bCommitted
					saved, err = w.UpsertProviderOutage(ctx, tc.mutate(existing))
					return err
				})
				aDone <- txResult{outage: saved, err: err}
			}()

			<-aRead

			var claimed providercapacity.Outage
			if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				var err error
				claimed, err = w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
					Scope:        scope,
					IssueID:      "wi_runner_b",
					RunnerID:     "runner_b",
					LeaseID:      "lease_runner_b",
					FencingToken: 42,
					ClaimedAt:    claimAt,
					ExpiresAt:    claimExpiresAt,
				})
				return err
			}); err != nil {
				t.Fatalf("tx B claim probe: %v", err)
			}
			close(bCommitted)

			res := <-aDone
			if res.err != nil {
				t.Fatalf("tx A upsert failed: %v", res.err)
			}

			var persisted providercapacity.Outage
			var found bool
			if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				persisted, found, err = r.MatchingProviderOutage(ctx, scope)
				return err
			}); err != nil {
				t.Fatalf("read persisted outage: %v", err)
			}
			if !found {
				t.Fatal("persisted outage missing after concurrent upsert")
			}

			for label, got := range map[string]providercapacity.Outage{
				"tx A returned": res.outage,
				"persisted":     persisted,
			} {
				if got.ProbeIssueID != claimed.ProbeIssueID ||
					got.ProbeRunnerID != claimed.ProbeRunnerID ||
					got.ProbeLeaseID != claimed.ProbeLeaseID ||
					got.ProbeFencingToken != claimed.ProbeFencingToken ||
					!got.ProbeClaimedAt.Equal(claimed.ProbeClaimedAt) ||
					!got.ProbeExpiresAt.Equal(claimed.ProbeExpiresAt) ||
					got.ProbeAttempts != claimed.ProbeAttempts ||
					!got.NextProbeAt.IsZero() ||
					got.LastProbeResult != "in_progress" {
					t.Fatalf("%s outage lost runner B claim:\ngot:  %+v\nwant: %+v", label, got, claimed)
				}
			}
		})
	}
}
