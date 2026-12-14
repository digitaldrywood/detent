package postgres_test

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestScheduledDecisionTenantReplay(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedRepository(t, repository, org)
		now := time.Now().UTC()
		input := progresscheck.CIFailure{Repository: "owner/repository", HeadSHA: "head", RunID: "run", RunAttempt: "1", JobID: "job", JobName: "test", ExitStatus: "failure"}
		want := progresscheck.CIDecision{Outcome: progresscheck.CISource, Target: "test", Reason: string(org)}
		err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			owner, ok := w.(policystore.ScheduledWriter)
			if !ok {
				t.Fatal("PostgreSQL scheduled decision owner is missing")
			}
			before, err := w.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			if usage, err := owner.StoreScheduledDecision(t.Context(), "prj_first", input, want, time.Now(), math.MaxInt64); err != nil || !usage.Applied {
				t.Fatalf("new decision accounting = %+v, %v", usage, err)
			}
			other := want
			other.Reason = "replacement"
			if usage, err := owner.StoreScheduledDecision(t.Context(), "prj_first", input, other, time.Now(), math.MaxInt64); err != nil || !usage.Allowed || usage.Applied {
				t.Fatalf("replayed decision accounting = %+v, %v", usage, err)
			}
			after, err := w.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			wantBytes := int64(72)
			if org == "org_second" {
				wantBytes = 74
			}
			if after-before != wantBytes {
				t.Fatalf("decision bytes = %d, want %d", after-before, wantBytes)
			}
			got, pending, err := owner.ReadScheduledDecision(t.Context(), "prj_first", input, "job", now)
			if err != nil {
				return err
			}
			if got != want || pending {
				t.Fatalf("decision = %+v, pending = %t, want %+v and final", got, pending, want)
			}
			if usage, err := owner.UpdateScheduledDecision(t.Context(), "prj_first", input, other, math.MaxInt64); err != nil || !usage.Applied {
				t.Fatalf("updated decision accounting = %+v, %v", usage, err)
			}
			updated, err := w.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			wantBytes = 74
			if org == "org_second" {
				wantBytes = 75
			}
			if updated-before != wantBytes {
				t.Fatalf("updated decision bytes = %d, want %d", updated-before, wantBytes)
			}
			input.HeadSHA = "changed"
			if _, _, err := owner.ReadScheduledDecision(t.Context(), "prj_first", input, "job", now); err == nil {
				t.Fatal("changed head replay accepted")
			}
			if usage, err := owner.UpdateScheduledDecision(t.Context(), "prj_first", input, want, math.MaxInt64); !errors.Is(err, corestore.ErrNotFound) || usage.Applied {
				t.Fatalf("changed head update = %+v, %v, want not found and no usage applied", usage, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		wantProjectBytes := int64(74)
		if org == "org_second" {
			wantProjectBytes = 75
		}
		var projectBytes int64
		if err := admin.QueryRowContext(t.Context(), `SELECT collaboration_bytes FROM scheduled_ci_project_storage WHERE organization_id=$1 AND project_id='prj_first'`, org).Scan(&projectBytes); err != nil || projectBytes != wantProjectBytes {
			t.Fatalf("%s project decision bytes = %d, want %d: %v", org, projectBytes, wantProjectBytes, err)
		}
		input.HeadSHA = "head"
		err = repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			owner := w.(policystore.ScheduledWriter)
			for _, step := range []struct {
				id   string
				at   time.Time
				want bool
			}{
				{"original", now, true},
				{"replacement", now, false},
				{"replacement", now.Add(time.Minute), true},
			} {
				got, err := owner.ClaimScheduledClassification(t.Context(), "prj_first", "job", step.id, step.at, step.at.Add(time.Minute))
				if err != nil || got != step.want {
					t.Fatalf("claim %s = %t, %v; want %t", step.id, got, err, step.want)
				}
			}
			if got, err := owner.ClaimScheduledClassification(t.Context(), "prj_first", "expired_job", "expired_claim", now.Add(-2*time.Minute), now.Add(-time.Minute)); err != nil || !got {
				t.Fatalf("expired claim seed = %t, %v; want true", got, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
			return w.PruneRequestBillingUsage(t.Context(), now, 128)
		})
		if err != nil {
			t.Fatal(err)
		}
		var expiredClaims int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM scheduled_ci_classification_claims WHERE organization_id=$1 AND job_key='expired_job'`, org).Scan(&expiredClaims); err != nil || expiredClaims != 0 {
			t.Fatalf("%s expired claims after retention = %d, want 0: %v", org, expiredClaims, err)
		}
		err = repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			owner := w.(policystore.ScheduledWriter)
			if released, err := owner.ReleaseScheduledClassification(t.Context(), "prj_first", "job", "original", nil); err != nil || released {
				t.Fatalf("expired owner release = %t, %v", released, err)
			}
			at := now.Add(time.Minute)
			for _, boundary := range []struct {
				at      time.Time
				pending bool
			}{{at, true}, {at.Add(time.Minute), false}} {
				_, pending, err := owner.ReadScheduledDecision(t.Context(), "prj_first", input, "job", boundary.at)
				if err != nil || pending != boundary.pending {
					t.Fatalf("pending at %s = %t, %v; want %t", boundary.at, pending, err, boundary.pending)
				}
			}
			if released, err := owner.ReleaseScheduledClassification(t.Context(), "prj_first", "job", "replacement", &at); err != nil || !released {
				t.Fatalf("live owner release after retention = %t, %v", released, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		input.HeadSHA, input.JobID = "head", "denied"
		denied := errors.New("storage allowance exhausted")
		err = repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			usage, err := w.(policystore.ScheduledWriter).StoreScheduledDecision(t.Context(), "prj_first", input, want, time.Now(), 0)
			if err != nil || usage.Allowed {
				t.Fatalf("decision over storage allowance = %+v, %v", usage, err)
			}
			return denied
		})
		if !errors.Is(err, denied) {
			t.Fatal(err)
		}
		err = repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			_, _, err := r.(policystore.ScheduledReader).ReadScheduledDecision(t.Context(), "prj_first", input, "job", now)
			return err
		})
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("decision over storage allowance persisted: %v", err)
		}
	}
}

func TestScheduledDecisionProjectDeletionReleasesStorage(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	var directDelete bool
	if err := admin.QueryRowContext(ctx, "SELECT has_table_privilege($1, 'scheduled_ci_decisions', 'DELETE')", postgres.RuntimeRoleName).Scan(&directDelete); err != nil {
		t.Fatal(err)
	}
	if directDelete {
		t.Error("runtime can directly delete a scheduled CI decision")
	}
	now := pgstoretest.HistoryAt()
	input := progresscheck.CIFailure{Repository: "owner/repository", HeadSHA: "head", RunID: "run", RunAttempt: "1", JobID: "job", JobName: "test", ExitStatus: "failure"}
	decision := progresscheck.CIDecision{Outcome: progresscheck.CISource, Target: "test", Reason: "assertion failed"}
	for _, org := range []tracker.OrganizationID{"org_first", "org_other"} {
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := pgstoretest.SeedCoreOrganization(ctx, w, org); err != nil {
				return err
			}
			if _, err := w.AdjustCollaborationBytes(ctx, 10, math.MaxInt64); err != nil {
				return err
			}
			for _, project := range []tracker.ProjectID{"prj_first", "prj_second"} {
				if _, err := w.CreateProject(ctx, corestore.Project{OrganizationID: org, ID: project, Name: string(project), Profile: "native"}); err != nil {
					return err
				}
				usage, err := w.(policystore.ScheduledWriter).StoreScheduledDecision(ctx, project, input, decision, now, math.MaxInt64)
				if err != nil || !usage.Applied {
					t.Fatalf("seed decision for %s/%s: %+v, %v", org, project, usage, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	rollback := errors.New("roll back project deletion")
	for _, step := range []struct {
		name     string
		rollback bool
		want     int64
	}{{"rolled back", true, 169}, {"committed", false, 90}} {
		t.Run(step.name, func(t *testing.T) {
			err := repository.WriteTenant(ctx, "org_first", corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.DeleteProject(ctx, "prj_first"); err != nil {
					return err
				}
				if step.rollback {
					return rollback
				}
				return nil
			})
			if step.rollback && !errors.Is(err, rollback) || !step.rollback && err != nil {
				t.Fatalf("delete project: %v", err)
			}
			if !step.rollback {
				err := repository.WriteTenant(ctx, "org_first", corestore.Serving, func(w tenantstore.Writer) error {
					return w.DeleteProject(ctx, "prj_first")
				})
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("repeat project deletion = %v, want not found", err)
				}
			}
			var subtotalExists bool
			if err := admin.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM scheduled_ci_project_storage WHERE organization_id='org_first' AND project_id='prj_first'
			)`).Scan(&subtotalExists); err != nil || subtotalExists != step.rollback {
				t.Fatalf("project storage subtotal exists = %t, want %t: %v", subtotalExists, step.rollback, err)
			}
			for _, tenant := range []struct {
				org     tracker.OrganizationID
				want    int64
				deleted bool
			}{{"org_first", step.want, !step.rollback}, {"org_other", 169, false}} {
				if err := repository.ReadTenant(ctx, tenant.org, corestore.Serving, func(r tenantstore.Reader) error {
					owner := r.(policystore.ScheduledReader)
					for _, project := range []tracker.ProjectID{"prj_first", "prj_second"} {
						got, _, err := owner.ReadScheduledDecision(ctx, project, input, "job", now)
						if tenant.deleted && project == "prj_first" {
							if !errors.Is(err, corestore.ErrNotFound) {
								t.Errorf("deleted project decision: %+v, %v", got, err)
							}
						} else if err != nil || got != decision {
							t.Errorf("surviving decision for %s/%s: %+v, %v", tenant.org, project, got, err)
						}
					}
					used, err := r.CollaborationBytes(ctx)
					if err != nil || used != tenant.want {
						t.Errorf("%s collaboration bytes = %d, want %d: %v", tenant.org, used, tenant.want, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestScheduledClassificationRetentionPreservesConcurrentReplacement(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	pgstoretest.SeedRepository(t, repository, "org_first")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := repository.WriteTenant(ctx, "org_first", corestore.Serving, func(w tenantstore.Writer) error {
		claimed, err := w.(policystore.ScheduledWriter).ClaimScheduledClassification(ctx, "prj_first", "job", "expired_receipt", now.Add(-2*time.Minute), now.Add(-time.Minute))
		if err != nil || !claimed {
			t.Fatalf("seed expired claim = %t, %v; want true", claimed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	replaced := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	renewed := make(chan error, 1)
	pruned := make(chan error, 1)
	renewDone := false
	pruneStarted := false
	pruneDone := false
	t.Cleanup(func() {
		unlock()
		if !renewDone {
			<-renewed
		}
		if pruneStarted && !pruneDone {
			<-pruned
		}
	})

	go func() {
		renewed <- repository.WriteTenant(ctx, "org_first", corestore.Serving, func(w tenantstore.Writer) error {
			claimed, err := w.(policystore.ScheduledWriter).ClaimScheduledClassification(ctx, "prj_first", "job", "live_receipt", now, now.Add(time.Minute))
			if err != nil {
				return err
			}
			if !claimed {
				return errors.New("concurrent replacement did not claim expired row")
			}
			close(replaced)
			<-release
			return nil
		})
	}()

	select {
	case <-replaced:
	case err := <-renewed:
		renewDone = true
		t.Fatalf("replacement exited before holding lock: %v", err)
	}

	pruneStarted = true
	go func() {
		pruned <- repository.WriteTenant(ctx, "org_first", corestore.Background, func(w tenantstore.Writer) error {
			return w.PruneRequestBillingUsage(ctx, now, 128)
		})
	}()

	testenv.WaitUntil(t, ctx, func() error {
		select {
		case err := <-pruned:
			pruneDone = true
			if err != nil {
				t.Fatalf("retention exited before waiting on replacement: %v", err)
			}
			return nil
		default:
		}
		var waiting bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%scheduled_ci_classification_claims%'
		)`).Scan(&waiting); err != nil {
			return err
		}
		if !waiting {
			return errors.New("retention is not yet waiting on replaced claim row")
		}
		return nil
	})

	unlock()
	if err := <-renewed; err != nil {
		renewDone = true
		t.Fatalf("replacement commit: %v", err)
	}
	renewDone = true
	if !pruneDone {
		if err := <-pruned; err != nil {
			pruneDone = true
			t.Fatalf("retention commit: %v", err)
		}
		pruneDone = true
	}

	if err := repository.WriteTenant(ctx, "org_first", corestore.Serving, func(w tenantstore.Writer) error {
		owner := w.(policystore.ScheduledWriter)
		locked, err := owner.LockScheduledClassification(ctx, "prj_first", "job", "live_receipt", now)
		if err != nil || !locked {
			t.Fatalf("live replacement claim lock after concurrent retention = %t, %v; want true", locked, err)
		}
		released, err := owner.ReleaseScheduledClassification(ctx, "prj_first", "job", "live_receipt", &now)
		if err != nil || !released {
			t.Fatalf("live replacement claim release after concurrent retention = %t, %v; want true", released, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
