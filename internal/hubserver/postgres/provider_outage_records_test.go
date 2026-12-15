package postgres_test

import (
	"fmt"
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
		name  string
		write func(w tenantstore.Writer, existing providercapacity.Outage) (providercapacity.Outage, error)
	}{
		{
			name: "ordinary_report_after_stale_read",
			write: func(w tenantstore.Writer, existing providercapacity.Outage) (providercapacity.Outage, error) {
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
				return w.UpsertProviderOutage(ctx, existing)
			},
		},
		{
			name: "status_observation_after_stale_read",
			write: func(w tenantstore.Writer, existing providercapacity.Outage) (providercapacity.Outage, error) {
				observed := claimstore.ProviderOutageObserved{
					DetectedAt:       existing.DetectedAt,
					ProbeAttempts:    existing.ProbeAttempts,
					HasProbeAttempts: true,
					UpdatedAt:        existing.UpdatedAt,
				}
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
				saved, updated, err := w.ObserveProviderOutageStatus(ctx, existing, observed)
				if err != nil {
					return providercapacity.Outage{}, err
				}
				if updated {
					return providercapacity.Outage{}, fmt.Errorf("expected stale status observation not to overwrite active probe claim: %+v", saved)
				}
				current, found, err := w.MatchingProviderOutage(ctx, scope)
				if err != nil {
					return providercapacity.Outage{}, err
				}
				if !found {
					return providercapacity.Outage{}, fmt.Errorf("expected claimed outage row to remain")
				}
				return current, nil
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
						return fmt.Errorf("tx A did not find seeded outage")
					}
					close(aRead)
					<-bCommitted
					saved, err = tc.write(w, existing)
					return err
				})
				aDone <- txResult{outage: saved, err: err}
			}()

			select {
			case <-aRead:
			case res := <-aDone:
				t.Fatalf("tx A exited before reading outage: err=%v outage=%+v", res.err, res.outage)
			}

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

	deferNextProbeAt := baseTime.Add(3 * time.Minute)
	releaseCases := []struct {
		name          string
		transition    func(w tenantstore.Writer, owner claimstore.ProviderOutageProbeOwner) (providercapacity.Outage, error)
		wantNextProbe time.Time
		wantResult    string
		wantDetail    string
		wantAttempts  int
	}{
		{
			name: "ordinary_report_does_not_resurrect_released_probe",
			transition: func(w tenantstore.Writer, owner claimstore.ProviderOutageProbeOwner) (providercapacity.Outage, error) {
				return w.ReleaseProviderOutageProbe(ctx, scope, owner, baseTime.Add(4*time.Second))
			},
			wantNextProbe: time.Time{},
			wantResult:    "in_progress",
			wantDetail:    "canary dispatch started",
			wantAttempts:  1,
		},
		{
			name: "ordinary_report_does_not_resurrect_deferred_probe_or_lose_backoff",
			transition: func(w tenantstore.Writer, owner claimstore.ProviderOutageProbeOwner) (providercapacity.Outage, error) {
				return w.DeferProviderOutageProbe(ctx, claimstore.ProviderOutageProbeDefer{
					Scope:           scope,
					Owner:           owner,
					FailedAt:        baseTime.Add(4 * time.Second),
					NextProbeAt:     deferNextProbeAt,
					LastProbeResult: "failed",
					LastProbeDetail: "canary error",
					UpdatedAt:       baseTime.Add(4 * time.Second),
				})
			},
			wantNextProbe: deferNextProbeAt,
			wantResult:    "failed",
			wantDetail:    "canary error",
			wantAttempts:  1,
		},
		{
			name: "ordinary_report_does_not_resurrect_recovered_probe",
			transition: func(w tenantstore.Writer, owner claimstore.ProviderOutageProbeOwner) (providercapacity.Outage, error) {
				deleted, found, err := w.RecoverProviderOutage(ctx, scope, owner, claimstore.ProviderOutageObserved{}, true, baseTime.Add(4*time.Second))
				if err != nil {
					return providercapacity.Outage{}, err
				}
				if !found {
					return providercapacity.Outage{}, fmt.Errorf("tx B expected active outage to recover")
				}
				return deleted, nil
			},
			wantNextProbe: seed.ResumeAt,
			wantResult:    "",
			wantDetail:    "",
			wantAttempts:  0,
		},
	}

	for _, tc := range releaseCases {
		t.Run(tc.name, func(t *testing.T) {
			owner := claimstore.ProviderOutageProbeOwner{
				IssueID:      "wi_runner_b",
				RunnerID:     "runner_b",
				LeaseID:      "lease_runner_b",
				FencingToken: 42,
				ProbeAttempt: 1,
			}
			if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				if _, _, err := w.DeleteProviderOutage(ctx, scope); err != nil {
					return err
				}
				if _, err := w.UpsertProviderOutage(ctx, seed); err != nil {
					return err
				}
				_, err := w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
					Scope:        scope,
					IssueID:      owner.IssueID,
					RunnerID:     owner.RunnerID,
					LeaseID:      owner.LeaseID,
					FencingToken: owner.FencingToken,
					ClaimedAt:    claimAt,
					ExpiresAt:    claimExpiresAt,
				})
				return err
			}); err != nil {
				t.Fatalf("seed claimed provider outage: %v", err)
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
					if !found || existing.ProbeIssueID != owner.IssueID {
						return fmt.Errorf("tx A expected active probe claim, got found=%t outage=%+v", found, existing)
					}
					close(aRead)
					<-bCommitted
					existing.Reason = "delayed ordinary report"
					existing.LastObservedAt = baseTime.Add(5 * time.Second)
					existing.UpdatedAt = baseTime.Add(5 * time.Second)
					saved, err = w.UpsertProviderOutage(ctx, existing)
					return err
				})
				aDone <- txResult{outage: saved, err: err}
			}()

			select {
			case <-aRead:
			case res := <-aDone:
				t.Fatalf("tx A exited before reading claimed outage: err=%v outage=%+v", res.err, res.outage)
			}

			if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := tc.transition(w, owner)
				return err
			}); err != nil {
				t.Fatalf("tx B transition probe: %v", err)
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
				t.Fatal("persisted outage missing after delayed report")
			}

			for label, got := range map[string]providercapacity.Outage{
				"tx A returned": res.outage,
				"persisted":     persisted,
			} {
				if got.ProbeIssueID != "" ||
					got.ProbeRunnerID != "" ||
					got.ProbeLeaseID != "" ||
					got.ProbeFencingToken != 0 ||
					!got.ProbeClaimedAt.IsZero() ||
					!got.ProbeExpiresAt.IsZero() {
					t.Fatalf("%s outage resurrected probe owner: %+v", label, got)
				}
				if !got.NextProbeAt.Equal(tc.wantNextProbe) ||
					got.LastProbeResult != tc.wantResult ||
					got.LastProbeDetail != tc.wantDetail ||
					got.ProbeAttempts != tc.wantAttempts {
					t.Fatalf("%s outage lost committed probe transition: got next=%s result=%q detail=%q attempts=%d, want next=%s result=%q detail=%q attempts=%d",
						label, got.NextProbeAt, got.LastProbeResult, got.LastProbeDetail, got.ProbeAttempts,
						tc.wantNextProbe, tc.wantResult, tc.wantDetail, tc.wantAttempts)
				}
			}
		})
	}

	t.Run("status_observation_does_not_recreate_recovered_outage", func(t *testing.T) {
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
			outage  providercapacity.Outage
			updated bool
			err     error
		}
		aDone := make(chan txResult, 1)
		go func() {
			var saved providercapacity.Outage
			var updated bool
			err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				existing, found, err := w.MatchingProviderOutage(ctx, scope)
				if err != nil {
					return err
				}
				if !found {
					return fmt.Errorf("tx A did not find seeded outage")
				}
				close(aRead)
				<-bCommitted
				observed := claimstore.ProviderOutageObserved{
					DetectedAt:       existing.DetectedAt,
					ProbeAttempts:    existing.ProbeAttempts,
					HasProbeAttempts: true,
					UpdatedAt:        existing.UpdatedAt,
				}
				existing.LastProbeAt = baseTime.Add(5 * time.Second)
				existing.NextProbeAt = baseTime.Add(time.Minute)
				existing.ProbeAttempts++
				existing.LastProbeResult = "status_exhausted"
				existing.LastProbeDetail = "delayed status observation"
				existing.UpdatedAt = baseTime.Add(5 * time.Second)
				saved, updated, err = w.ObserveProviderOutageStatus(ctx, existing, observed)
				return err
			})
			aDone <- txResult{outage: saved, updated: updated, err: err}
		}()

		select {
		case <-aRead:
		case res := <-aDone:
			t.Fatalf("tx A exited before reading outage: err=%v outage=%+v", res.err, res.outage)
		}

		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			observed := claimstore.ProviderOutageObserved{
				DetectedAt:       seed.DetectedAt,
				ProbeAttempts:    seed.ProbeAttempts,
				HasProbeAttempts: true,
				UpdatedAt:        seed.UpdatedAt,
			}
			_, found, err := w.RecoverProviderOutage(ctx, scope, claimstore.ProviderOutageProbeOwner{}, observed, false, baseTime.Add(4*time.Second))
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("tx B expected active outage to recover")
			}
			return nil
		}); err != nil {
			t.Fatalf("tx B recover outage: %v", err)
		}
		close(bCommitted)

		res := <-aDone
		if res.err != nil {
			t.Fatalf("tx A observe status failed: %v", res.err)
		}
		if res.updated {
			t.Fatalf("tx A observe status unexpectedly updated recovered outage: %+v", res.outage)
		}

		var outages []providercapacity.Outage
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			outages, err = r.ListProviderOutages(ctx)
			return err
		}); err != nil {
			t.Fatalf("replacement list outages: %v", err)
		}
		if len(outages) != 0 {
			t.Fatalf("replacement saw recreated outage after recovery: %+v", outages)
		}
	})

	t.Run("status_observation_does_not_overwrite_committed_defer", func(t *testing.T) {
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
			outage  providercapacity.Outage
			updated bool
			err     error
		}
		aDone := make(chan txResult, 1)
		go func() {
			var saved providercapacity.Outage
			var updated bool
			err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				existing, found, err := w.MatchingProviderOutage(ctx, scope)
				if err != nil {
					return err
				}
				if !found {
					return fmt.Errorf("tx A did not find seeded outage")
				}
				observed := claimstore.ProviderOutageObserved{
					DetectedAt:       existing.DetectedAt,
					ProbeAttempts:    existing.ProbeAttempts,
					HasProbeAttempts: true,
					UpdatedAt:        existing.UpdatedAt,
				}
				close(aRead)
				<-bCommitted
				existing.LastProbeAt = baseTime.Add(5 * time.Second)
				existing.NextProbeAt = baseTime.Add(time.Minute)
				existing.ProbeAttempts++
				existing.LastProbeResult = "status_exhausted"
				existing.LastProbeDetail = "delayed status observation"
				existing.UpdatedAt = baseTime.Add(5 * time.Second)
				saved, updated, err = w.ObserveProviderOutageStatus(ctx, existing, observed)
				return err
			})
			aDone <- txResult{outage: saved, updated: updated, err: err}
		}()

		select {
		case <-aRead:
		case res := <-aDone:
			t.Fatalf("tx A exited before reading outage: err=%v outage=%+v", res.err, res.outage)
		}

		owner := claimstore.ProviderOutageProbeOwner{
			IssueID:      "wi_runner_b",
			RunnerID:     "runner_b",
			LeaseID:      "lease_runner_b",
			FencingToken: 42,
			ProbeAttempt: 1,
		}
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
				Scope:        scope,
				IssueID:      owner.IssueID,
				RunnerID:     owner.RunnerID,
				LeaseID:      owner.LeaseID,
				FencingToken: owner.FencingToken,
				ClaimedAt:    claimAt,
				ExpiresAt:    claimExpiresAt,
			}); err != nil {
				return err
			}
			_, err := w.DeferProviderOutageProbe(ctx, claimstore.ProviderOutageProbeDefer{
				Scope:           scope,
				Owner:           owner,
				FailedAt:        baseTime.Add(4 * time.Second),
				NextProbeAt:     deferNextProbeAt,
				LastProbeResult: "failed",
				LastProbeDetail: "canary error",
				UpdatedAt:       baseTime.Add(4 * time.Second),
			})
			return err
		}); err != nil {
			t.Fatalf("tx B claim and defer probe: %v", err)
		}
		close(bCommitted)

		res := <-aDone
		if res.err != nil {
			t.Fatalf("tx A observe status failed: %v", res.err)
		}
		if res.updated {
			t.Fatalf("tx A observe status unexpectedly overwrote committed defer: %+v", res.outage)
		}

		var persisted providercapacity.Outage
		var found bool
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			persisted, found, err = r.MatchingProviderOutage(ctx, scope)
			return err
		}); err != nil {
			t.Fatalf("fresh read after delayed status observation: %v", err)
		}
		if !found {
			t.Fatal("persisted outage missing after delayed status observation")
		}
		if persisted.ProbeIssueID != "" ||
			persisted.ProbeAttempts != 1 ||
			!persisted.NextProbeAt.Equal(deferNextProbeAt) ||
			persisted.LastProbeResult != "failed" ||
			persisted.LastProbeDetail != "canary error" {
			t.Fatalf("fresh reader lost committed defer: got %+v, want unowned attempt 1 next=%s result=failed detail=%q", persisted, deferNextProbeAt, "canary error")
		}
	})
	t.Run("older report after newer metered commit", func(t *testing.T) {
		key := scope
		key.Provider = "other-provider"
		older := seed
		older.Scope = key
		newer := older
		newer.LastObservedAt = baseTime
		newer.UpdatedAt = baseTime
		newer.Kind = "usage_limit"
		newer.Reason = "metered capacity exhausted"
		newer.Trigger = "provider_status"
		newer.ResetAt = baseTime.Add(time.Hour)
		newer.ResumeAt = newer.ResetAt.Add(time.Minute)
		newer.NextProbeAt = baseTime.Add(5 * time.Minute)

		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.UpsertProviderOutage(ctx, newer)
			return err
		}); err != nil {
			t.Fatalf("commit newer metered outage: %v", err)
		}
		older.UpdatedAt = baseTime.Add(time.Second)
		var returned providercapacity.Outage
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			var err error
			returned, err = w.UpsertProviderOutage(ctx, older)
			return err
		}); err != nil {
			t.Fatalf("apply delayed 503: %v", err)
		}
		var persisted providercapacity.Outage
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var found bool
			var err error
			persisted, found, err = r.MatchingProviderOutage(ctx, key)
			if err == nil && !found {
				return fmt.Errorf("missing committed outage")
			}
			return err
		}); err != nil {
			t.Fatalf("read committed outage: %v", err)
		}
		for _, got := range []providercapacity.Outage{returned, persisted} {
			if got != newer {
				t.Fatalf("outage after older 503 = %+v, want %+v", got, newer)
			}
		}
	})

	t.Run("ordinary_report_preserves_committed_credential_reset", func(t *testing.T) {
		resetAt := baseTime.Add(10 * time.Second)
		for _, tc := range []struct {
			name       string
			observedAt time.Time
			updatedAt  time.Time
		}{
			{
				name:       "earlier_observation",
				observedAt: baseTime.Add(5 * time.Second),
				updatedAt:  baseTime.Add(12 * time.Second),
			},
			{
				name:       "same_timestamp_observation",
				observedAt: resetAt,
				updatedAt:  resetAt,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				key := scope
				key.Provider = "cred-reset-" + tc.name
				seeded := providercapacity.Outage{
					Scope:           key,
					Kind:            "http_503",
					Reason:          "upstream 503 with backoff",
					Trigger:         "worker_failure",
					DetectedAt:      baseTime.Add(-20 * time.Minute),
					LastObservedAt:  baseTime,
					ResumeAt:        baseTime.Add(20 * time.Minute),
					NextProbeAt:     baseTime.Add(20 * time.Minute),
					LastProbeAt:     baseTime,
					LastProbeResult: "capacity_exhausted",
					LastProbeDetail: "attempt 2 failed",
					ProbeAttempts:   2,
					UpdatedAt:       baseTime,
				}
				if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					if _, _, err := w.DeleteProviderOutage(ctx, key); err != nil {
						return err
					}
					_, err := w.UpsertProviderOutage(ctx, seeded)
					return err
				}); err != nil {
					t.Fatalf("seed outage with attempts: %v", err)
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
						existing, found, err := w.ProviderOutage(ctx, key)
						if err != nil {
							return err
						}
						if !found || existing.ProbeAttempts != 2 {
							return fmt.Errorf("tx A expected attempt-2 outage, got found=%t outage=%+v", found, existing)
						}
						close(aRead)
						<-bCommitted
						existing.Reason = "delayed ordinary report before credential change"
						existing.LastObservedAt = tc.observedAt
						existing.ResumeAt = tc.observedAt.Add(20 * time.Minute)
						existing.NextProbeAt = tc.observedAt.Add(20 * time.Minute)
						existing.UpdatedAt = tc.updatedAt
						saved, err = w.UpsertProviderOutage(ctx, existing)
						return err
					})
					aDone <- txResult{outage: saved, err: err}
				}()

				select {
				case <-aRead:
				case res := <-aDone:
					t.Fatalf("tx A exited before reading outage: err=%v outage=%+v", res.err, res.outage)
				}

				if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					scheduled, ok, err := w.ScheduleProviderOutageProbe(ctx, key, resetAt)
					if err != nil {
						return err
					}
					if !ok || scheduled.ProbeAttempts != 0 || !scheduled.NextProbeAt.Equal(resetAt) {
						return fmt.Errorf("tx B schedule reset = (%+v, %t), want attempts=0 next=%s", scheduled, ok, resetAt)
					}
					return nil
				}); err != nil {
					t.Fatalf("tx B credential reset: %v", err)
				}
				close(bCommitted)

				res := <-aDone
				if res.err != nil {
					t.Fatalf("tx A delayed upsert failed: %v", res.err)
				}

				var persisted providercapacity.Outage
				var found bool
				if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					persisted, found, err = r.ProviderOutage(ctx, key)
					return err
				}); err != nil {
					t.Fatalf("fresh runner read after credential reset race: %v", err)
				}
				if !found {
					t.Fatal("outage missing after credential reset race")
				}

				for label, got := range map[string]providercapacity.Outage{
					"tx A returned": res.outage,
					"fresh read":    persisted,
				} {
					evaluated := got.EvaluateProbe(resetAt)
					if got.ProbeAttempts != 0 || !got.NextProbeAt.Equal(resetAt) || !evaluated.ProbeEligible || evaluated.ProbeDueReason != "next_probe_due" {
						t.Fatalf("%s lost committed credential reset: attempts=%d next=%s eligible=%t reason=%q (want attempts=0 next=%s eligible=true reason=next_probe_due)",
							label, got.ProbeAttempts, got.NextProbeAt, evaluated.ProbeEligible, evaluated.ProbeDueReason, resetAt)
					}
				}
			})
		}
	})

}

func TestMatchingProviderOutageForReportPrecedence(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1})
	ctx := t.Context()

	orgA := tracker.OrganizationID("org_outage_precedence_a")
	orgB := tracker.OrganizationID("org_outage_precedence_b")
	pgstoretest.SeedTenantAccess(t, repository, orgA)
	pgstoretest.SeedTenantAccess(t, repository, orgB)

	baseTime := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	exactScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	backendWideScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex"}
	providerOnlyScope := providercapacity.OutageScope{Provider: "openai"}
	unrelatedScope := providercapacity.OutageScope{BackendID: "claude", BackendKind: "claude", Provider: "anthropic"}

	seed := func(org tracker.OrganizationID, scope providercapacity.OutageScope, reason string) {
		t.Helper()
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.UpsertProviderOutage(ctx, providercapacity.Outage{
				Scope:          scope,
				Kind:           "http_503",
				Reason:         reason,
				DetectedAt:     baseTime,
				LastObservedAt: baseTime,
				ResumeAt:       baseTime.Add(5 * time.Minute),
				NextProbeAt:    baseTime.Add(time.Minute),
				UpdatedAt:      baseTime,
			})
			return err
		}); err != nil {
			t.Fatalf("seed outage %+v: %v", scope, err)
		}
	}

	seed(orgA, providerOnlyScope, "provider-only")
	seed(orgA, backendWideScope, "backend-wide")
	seed(orgA, exactScope, "exact-backend-provider")
	seed(orgA, unrelatedScope, "unrelated-claude")
	seed(orgB, exactScope, "other-tenant-exact")

	report := providercapacity.Report{Backend: "codex", Provider: "openai"}
	readMatch := func(org tracker.OrganizationID, rep providercapacity.Report) (providercapacity.Outage, bool) {
		t.Helper()
		var out providercapacity.Outage
		var found bool
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			out, found, err = r.MatchingProviderOutageForReport(ctx, rep)
			return err
		}); err != nil {
			t.Fatalf("MatchingProviderOutageForReport(%s, %+v): %v", org, rep, err)
		}
		return out, found
	}

	got, found := readMatch(orgA, report)
	if !found || got.Scope != exactScope || got.Reason != "exact-backend-provider" {
		t.Fatalf("first precedence match = (%+v, %v), want exact scope %+v", got, found, exactScope)
	}

	emptyProviderReport := providercapacity.Report{Backend: "codex"}
	gotEmpty, foundEmpty := readMatch(orgA, emptyProviderReport)
	if !foundEmpty || gotEmpty.Scope != backendWideScope || gotEmpty.Reason != "backend-wide" {
		t.Fatalf("empty-provider precedence match = (%+v, %v), want backend-wide %+v", gotEmpty, foundEmpty, backendWideScope)
	}

	var allOrgA []providercapacity.Outage
	if err := repository.ReadTenant(ctx, orgA, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		allOrgA, err = r.ListProviderOutages(ctx)
		return err
	}); err != nil {
		t.Fatalf("ListProviderOutages(orgA): %v", err)
	}
	for _, rep := range []providercapacity.Report{report, emptyProviderReport, {Backend: "gemini", Provider: "google"}} {
		pgMatch, pgFound := readMatch(orgA, rep)
		goMatch, goFound := providercapacity.SelectMatchingOutageForReport(allOrgA, rep)
		if pgFound != goFound || (pgFound && pgMatch.Scope != goMatch.Scope) {
			t.Fatalf("report %+v: postgres=(%+v, %t), helper=(%+v, %t)", rep, pgMatch.Scope, pgFound, goMatch.Scope, goFound)
		}
	}

	if err := repository.WriteTenant(ctx, orgA, corestore.Serving, func(w tenantstore.Writer) error {
		deleted, ok, err := w.DeleteProviderOutage(ctx, exactScope)
		if err != nil {
			return err
		}
		if !ok || deleted.Scope != exactScope {
			return fmt.Errorf("DeleteProviderOutage(%+v) = (%+v, %v)", exactScope, deleted, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("delete exact scope: %v", err)
	}

	got, found = readMatch(orgA, report)
	if !found || got.Scope != backendWideScope || got.Reason != "backend-wide" {
		t.Fatalf("second precedence match after exact delete = (%+v, %v), want backend-wide %+v", got, found, backendWideScope)
	}

	if err := repository.WriteTenant(ctx, orgA, corestore.Serving, func(w tenantstore.Writer) error {
		_, _, err := w.DeleteProviderOutage(ctx, backendWideScope)
		return err
	}); err != nil {
		t.Fatalf("delete backend-wide scope: %v", err)
	}

	got, found = readMatch(orgA, report)
	if !found || got.Scope != providerOnlyScope || got.Reason != "provider-only" {
		t.Fatalf("third precedence match = (%+v, %v), want provider-only %+v", got, found, providerOnlyScope)
	}

	if _, found := readMatch(orgA, providercapacity.Report{Backend: "gemini", Provider: "google"}); found {
		t.Fatal("unrelated report unexpectedly matched an outage")
	}

	gotB, foundB := readMatch(orgB, report)
	if !foundB || gotB.Scope != exactScope || gotB.Reason != "other-tenant-exact" {
		t.Fatalf("orgB match = (%+v, %v), want untouched other-tenant-exact", gotB, foundB)
	}
}

func TestListProviderOutagesByLeaseFiltersByTenantLeaseAndFence(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1})
	ctx := t.Context()

	orgA := tracker.OrganizationID("org_outage_lease_a")
	orgB := tracker.OrganizationID("org_outage_lease_b")
	pgstoretest.SeedTenantAccess(t, repository, orgA)
	pgstoretest.SeedTenantAccess(t, repository, orgB)

	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	codexScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	claudeScope := providercapacity.OutageScope{BackendID: "claude", BackendKind: "claude", Provider: "anthropic"}
	geminiScope := providercapacity.OutageScope{BackendID: "gemini", BackendKind: "gemini", Provider: "google"}

	seedAndClaim := func(org tracker.OrganizationID, scope providercapacity.OutageScope, leaseID string, fence int64) {
		t.Helper()
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.UpsertProviderOutage(ctx, providercapacity.Outage{
				Scope:          scope,
				Kind:           "http_503",
				Reason:         "upstream 503",
				DetectedAt:     baseTime,
				LastObservedAt: baseTime,
				ResumeAt:       baseTime,
				NextProbeAt:    baseTime,
				UpdatedAt:      baseTime,
			}); err != nil {
				return err
			}
			if leaseID == "" {
				return nil
			}
			_, err := w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
				Scope:        scope,
				IssueID:      "wi_" + scope.BackendID,
				RunnerID:     "runner_1",
				LeaseID:      leaseID,
				FencingToken: fence,
				ClaimedAt:    baseTime,
				ExpiresAt:    baseTime.Add(10 * time.Minute),
			})
			return err
		}); err != nil {
			t.Fatalf("seedAndClaim(%s, %+v, %q, %d): %v", org, scope, leaseID, fence, err)
		}
	}

	seedAndClaim(orgA, codexScope, "lease_target", 7)
	seedAndClaim(orgA, claudeScope, "lease_other", 7)
	seedAndClaim(orgA, geminiScope, "", 0)
	seedAndClaim(orgB, codexScope, "lease_target", 7)

	readByLease := func(org tracker.OrganizationID, leaseID string, fence int64) []providercapacity.Outage {
		t.Helper()
		var rows []providercapacity.Outage
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			rows, err = r.ListProviderOutagesByLease(ctx, leaseID, fence)
			return err
		}); err != nil {
			t.Fatalf("ListProviderOutagesByLease(%s, %q, %d): %v", org, leaseID, fence, err)
		}
		return rows
	}

	gotA := readByLease(orgA, "lease_target", 7)
	if len(gotA) != 1 || gotA[0].Scope != codexScope || gotA[0].ProbeLeaseID != "lease_target" || gotA[0].ProbeFencingToken != 7 {
		t.Fatalf("orgA target lease rows = %+v, want only codexScope for lease_target fence 7", gotA)
	}
	if wrongFence := readByLease(orgA, "lease_target", 8); len(wrongFence) != 0 {
		t.Fatalf("orgA wrong fence rows = %+v, want empty", wrongFence)
	}
	if otherLease := readByLease(orgA, "lease_other", 7); len(otherLease) != 1 || otherLease[0].Scope != claudeScope {
		t.Fatalf("orgA other lease rows = %+v, want only claudeScope", otherLease)
	}
	if gotB := readByLease(orgB, "lease_target", 7); len(gotB) != 1 || gotB[0].Scope != codexScope {
		t.Fatalf("orgB target lease rows = %+v, want isolated orgB codexScope", gotB)
	}
}
