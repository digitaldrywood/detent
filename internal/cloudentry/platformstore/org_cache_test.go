package platformstore

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type orgQueryCounter struct {
	lookups atomic.Int64
}

func (c *orgQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM platform.organizations WHERE id=$1") && !strings.Contains(data.SQL, "FOR UPDATE") {
		c.lookups.Add(1)
	}
	return ctx
}

func (*orgQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func tracedRepository(t *testing.T, admin *sql.DB, cfg Config, counter *orgQueryCounter) *Repository {
	t.Helper()
	name := "example_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.ExecContext(t.Context(), "CREATE ROLE "+quoted+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(password)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline, ok := t.Deadline()
		if !ok {
			t.Error("missing process deadline")
			return
		}
		ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP OWNED BY "+quoted); err != nil {
			t.Error(err)
		}
		if _, err := admin.ExecContext(ctx, "DROP ROLE "+quoted); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.ExecContext(t.Context(), "GRANT "+postgres.PlatformRoleName+" TO "+quoted); err != nil {
		t.Fatal(err)
	}
	native := template.NativeConfig(t, admin, name, password)
	native.MaxConns = 3
	native.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), native)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r, err := New(t.Context(), pool, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestOrganizationReadCacheBehavior(t *testing.T) {
	t.Parallel()
	db := template.Database(t)
	now := time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC)
	cfg := testConfig(t)
	cfg.Now = func() time.Time { return now }
	counter := &orgQueryCounter{}
	r := tracedRepository(t, db, cfg, counter)
	seedOrganizations(t, r)

	t.Run("repeated reads avoid redundant DB queries and isolate organizations", func(t *testing.T) {
		counter.lookups.Store(0)
		first, err := r.Organization(t.Context(), "org_first")
		if err != nil || first.ID != "org_first" || first.Name != "Example first" {
			t.Fatalf("first=%+v err=%v", first, err)
		}
		second, err := r.Organization(t.Context(), "org_second")
		if err != nil || second.ID != "org_second" || second.Name != "Example second" {
			t.Fatalf("second=%+v err=%v", second, err)
		}
		if got := counter.lookups.Load(); got != 2 {
			t.Fatalf("cold lookups=%d want 2", got)
		}
		for range 5 {
			gotFirst, err := r.Organization(t.Context(), "org_first")
			if err != nil || gotFirst.ID != "org_first" || gotFirst.ProviderID != first.ProviderID || gotFirst.Endpoint != first.Endpoint {
				t.Fatalf("cached first=%+v err=%v", gotFirst, err)
			}
			gotSecond, err := r.Organization(t.Context(), "org_second")
			if err != nil || gotSecond.ID != "org_second" || gotSecond.ProviderID != second.ProviderID || gotSecond.Endpoint != second.Endpoint {
				t.Fatalf("cached second=%+v err=%v", gotSecond, err)
			}
		}
		if got := counter.lookups.Load(); got != 2 {
			t.Fatalf("cached lookups=%d want 2", got)
		}
		if _, err := r.OrganizationUncached(t.Context(), corestore.Serving, "org_first"); err != nil {
			t.Fatal(err)
		}
		if got := counter.lookups.Load(); got != 3 {
			t.Fatalf("uncached lookups=%d want 3", got)
		}
		now = now.Add(organizationCacheTTL)
		if _, err := r.Organization(t.Context(), "org_first"); err != nil {
			t.Fatal(err)
		}
		if got := counter.lookups.Load(); got != 4 {
			t.Fatalf("post-ttl lookups=%d want 4", got)
		}
	})

	cases := []struct {
		name              string
		mutate            func(t *testing.T)
		wantState         string
		wantName          string
		wantSlug          string
		wantGeneration    int64
		wantSecondCached  bool
		wantFirstRecached bool
	}{
		{
			name: "Register invalidates mutated org only",
			mutate: func(t *testing.T) {
				t.Helper()
				changed, err := r.Register(t.Context(), Organization{
					ID:         "org_first",
					ProviderID: "provider_first",
					Name:       "First Renamed",
					State:      "ready",
					Endpoint:   "unix:/example/first-v2.sock",
					Generation: 2,
				})
				if err != nil || !changed {
					t.Fatalf("register changed=%v err=%v", changed, err)
				}
			},
			wantState:         "ready",
			wantName:          "First Renamed",
			wantGeneration:    2,
			wantSecondCached:  true,
			wantFirstRecached: true,
		},
		{
			name: "ExecOrganizationMutation invalidates mutated org only",
			mutate: func(t *testing.T) {
				t.Helper()
				if _, err := r.ExecOrganizationMutation(t.Context(), corestore.Serving, "org_first", "UPDATE platform.organizations SET name=$1 WHERE id=$2", "First Updated", "org_first"); err != nil {
					t.Fatal(err)
				}
			},
			wantState:         "ready",
			wantName:          "First Updated",
			wantGeneration:    2,
			wantSecondCached:  true,
			wantFirstRecached: true,
		},
		{
			name: "EntryTransaction MarkOrganizationMutated invalidates on commit only",
			mutate: func(t *testing.T) {
				t.Helper()
				tx, err := r.BeginEntry(t.Context(), corestore.Serving, false)
				if err != nil {
					t.Fatal(err)
				}
				tx.MarkOrganizationMutated("org_first")
				if _, err := tx.Exec(t.Context(), "UPDATE platform.organizations SET slug=$1 WHERE id=$2", "first-new-slug", "org_first"); err != nil {
					_ = tx.Rollback(t.Context())
					t.Fatal(err)
				}
				if err := tx.Commit(t.Context()); err != nil {
					t.Fatal(err)
				}
			},
			wantState:         "ready",
			wantName:          "First Updated",
			wantSlug:          "first-new-slug",
			wantGeneration:    2,
			wantSecondCached:  true,
			wantFirstRecached: true,
		},
		{
			name: "raw ExecEntry state transition invalidates immediately and non-ready is not cached",
			mutate: func(t *testing.T) {
				t.Helper()
				if _, err := r.ExecEntry(t.Context(), corestore.Serving, "UPDATE platform.organizations SET state='deleting' WHERE id='org_first'"); err != nil {
					t.Fatal(err)
				}
			},
			wantState:         "deleting",
			wantName:          "First Updated",
			wantSlug:          "first-new-slug",
			wantGeneration:    2,
			wantSecondCached:  false,
			wantFirstRecached: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Organization(t.Context(), "org_first"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Organization(t.Context(), "org_second"); err != nil {
				t.Fatal(err)
			}
			counter.lookups.Store(0)

			tc.mutate(t)

			gotFirst, err := r.Organization(t.Context(), "org_first")
			if err != nil {
				t.Fatal(err)
			}
			if gotFirst.State != tc.wantState || gotFirst.Name != tc.wantName || gotFirst.Generation != tc.wantGeneration || (tc.wantSlug != "" && gotFirst.Slug != tc.wantSlug) {
				t.Fatalf("gotFirst=%+v want state=%q name=%q slug=%q gen=%d", gotFirst, tc.wantState, tc.wantName, tc.wantSlug, tc.wantGeneration)
			}
			if got := counter.lookups.Load(); got != 1 {
				t.Fatalf("post-mutation first lookup count=%d want 1", got)
			}

			gotSecond, err := r.Organization(t.Context(), "org_second")
			if err != nil || gotSecond.ID != "org_second" {
				t.Fatalf("gotSecond=%+v err=%v", gotSecond, err)
			}
			wantAfterSecond := int64(1)
			if !tc.wantSecondCached {
				wantAfterSecond = 2
			}
			if got := counter.lookups.Load(); got != wantAfterSecond {
				t.Fatalf("after second lookup count=%d want %d", got, wantAfterSecond)
			}

			if _, err := r.Organization(t.Context(), "org_first"); err != nil {
				t.Fatal(err)
			}
			wantAfterRepeat := wantAfterSecond
			if !tc.wantFirstRecached {
				wantAfterRepeat++
			}
			if got := counter.lookups.Load(); got != wantAfterRepeat {
				t.Fatalf("after repeat first lookup count=%d want %d", got, wantAfterRepeat)
			}
		})
	}
}

func TestOrganizationCacheBoundsAndEpochGuard(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC)

	t.Run("enforces bounded capacity", func(t *testing.T) {
		cache := newOrganizationCache(5*time.Second, 2)
		for _, id := range []tracker.OrganizationID{"org_1", "org_2", "org_3"} {
			epoch := cache.currentEpoch()
			cache.putIfEpoch(Organization{ID: id, State: "ready"}, now, epoch)
		}
		if got := cache.len(); got != 2 {
			t.Fatalf("len=%d want 2", got)
		}
		if _, ok := cache.get("org_1", now); ok {
			t.Fatal("oldest entry org_1 should have been evicted")
		}
		for _, id := range []tracker.OrganizationID{"org_2", "org_3"} {
			if _, ok := cache.get(id, now); !ok {
				t.Fatalf("entry %s should remain cached", id)
			}
		}
	})

	t.Run("rejects stale repopulation after concurrent invalidation", func(t *testing.T) {
		cache := newOrganizationCache(5*time.Second, 8)
		staleEpoch := cache.currentEpoch()
		cache.delete("org_alpha")
		cache.putIfEpoch(Organization{ID: "org_alpha", State: "ready"}, now, staleEpoch)
		if _, ok := cache.get("org_alpha", now); ok {
			t.Fatal("stale read repopulated cache after invalidation")
		}
	})

	t.Run("never caches non-ready organizations", func(t *testing.T) {
		cache := newOrganizationCache(5*time.Second, 8)
		for _, state := range []string{"requested", "allocating", "failed", "disabled", "deleting", "deleted"} {
			epoch := cache.currentEpoch()
			cache.putIfEpoch(Organization{ID: tracker.OrganizationID("org_" + state), State: state}, now, epoch)
		}
		if got := cache.len(); got != 0 {
			t.Fatalf("len=%d want 0", got)
		}
	})

	t.Run("mutatesOrganizationsTable classification", func(t *testing.T) {
		cases := []struct {
			query string
			want  bool
		}{
			{"UPDATE platform.organizations SET state='deleting' WHERE id='org_alpha'", true},
			{"  update\n\tplatform.organizations set name=$1 where id=$2", true},
			{"INSERT INTO platform.organizations(id) VALUES($1)", true},
			{"DELETE FROM platform.organizations WHERE id=$1", true},
			{"TRUNCATE platform.organizations CASCADE", true},
			{"INSERT INTO platform.archive_storage_bindings(organization_id) SELECT $1 WHERE EXISTS(SELECT 1 FROM platform.organizations WHERE id=$2 AND state='ready')", false},
			{"UPDATE platform.organization_slugs SET slug=$1 WHERE organization_id=$2", false},
			{"SELECT * FROM platform.organizations WHERE id=$1", false},
		}
		for _, tc := range cases {
			if got := mutatesOrganizationsTable(tc.query); got != tc.want {
				t.Fatalf("mutatesOrganizationsTable(%q)=%v want %v", tc.query, got, tc.want)
			}
		}
	})
}
