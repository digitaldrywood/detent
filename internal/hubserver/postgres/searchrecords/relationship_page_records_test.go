package searchrecords_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRelationshipReadModelPreservesPageScope(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	everything := corestore.RelationshipVisibility{Projects: []tracker.ProjectID{"prj_first", "prj_second"}}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedTenantAccess(t, repository, org)
		pgstoretest.SeedRepository(t, repository, org)
		backfillPageFixture(t, repository, org)
		for _, size := range []int{2, 50} {
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				for index := range size {
					id := tracker.NativeWorkItemID(fmt.Sprintf("wi_page_%d_%d", size, index))
					_, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: "prj_second", NativeID: id, Number: int64(size*100 + index), Title: string(org) + " target"})
					if err != nil {
						return err
					}
					if err := w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: org, ProjectID: "prj_first", WorkItemID: "wi_first_1", RelatedProjectID: "prj_second", RelatedWorkItemID: id, Type: "dependency"}, "add", pgstoretest.HistoryAt()); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			projected := false
			for attempts := 0; attempts < 500; attempts++ {
				var candidate viewstore.PageCandidate
				var source corestore.RelationshipPage
				if err := repository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
					var err error
					candidate, err = r.(viewstore.WorkItemPageReader).NextWorkItemPageCandidate(t.Context())
					if err != nil {
						return err
					}
					if candidate.Kind == "relationships" && candidate.WorkItemID == "wi_first_1" {
						source, err = r.Relationships(t.Context(), candidate.ProjectID, candidate.WorkItemID, candidate.After, corestore.MaxPageSize)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
					if err := w.(viewstore.WorkItemPageWriter).AdvanceWorkItemPageCursor(t.Context(), candidate); err != nil {
						return err
					}
					if candidate.Kind != "relationships" || candidate.WorkItemID != "wi_first_1" {
						return nil
					}
					records := []viewstore.RelationshipPageRecord{}
					for _, relation := range source.Items {
						records = append(records, viewstore.RelationshipPageRecord{Relationship: relation, Identifier: string(relation.RelatedProjectID) + "#" + fmt.Sprint(relation.Number), WebURL: "https://example.test/issue"})
					}

					if len(records) > 1 {
						first := records[0].Relationship
						next := corestore.RelationshipCursor{Type: first.Type, Direction: first.Direction, RelatedProjectID: first.RelatedProjectID, RelatedWorkItemID: first.RelatedWorkItemID}
						if err := w.(viewstore.RelationshipPageWriter).PublishRelationshipPage(t.Context(), candidate, records[:1], next); err != nil {
							return err
						}
						if _, err := w.(viewstore.RelationshipPageReader).RelationshipPageRecords(t.Context(), candidate.ProjectID, candidate.WorkItemID, corestore.RelationshipCursor{}, 1, everything); !errors.Is(err, viewstore.ErrPagePending) {
							t.Fatalf("incomplete generation returned success: %v", err)
						}
					}
					projected = true
					return w.(viewstore.RelationshipPageWriter).PublishRelationshipPage(t.Context(), candidate, records, source.Next)
				}); err != nil {
					t.Fatal(err)
				}
				if projected {
					break
				}
			}
			if !projected {
				t.Fatal("relationship projection did not reach fixture source")
			}
			var retired int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM native_relationship_pages p JOIN native_relationship_page_heads h USING(organization_id,project_id,work_item_id) WHERE p.organization_id=$1 AND p.generation<>h.generation`, org).Scan(&retired); err != nil {
				t.Fatal(err)
			}
			if retired != 0 {
				t.Errorf("obsolete small relationship generations=%d, want zero", retired)
			}
			for _, limit := range []int{1, 2} {
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					rows, err := r.(viewstore.RelationshipPageReader).RelationshipPageRecords(t.Context(), "prj_first", "wi_first_1", corestore.RelationshipCursor{}, limit, everything)
					if err != nil {
						return err
					}
					want := limit + 1
					if size == 2 && limit == 2 {
						want = 2
					}
					if len(rows) != want {
						t.Fatalf("size=%d limit=%d rows=%d", size, limit, len(rows))
					}
					for _, row := range rows {
						if row.Relationship.Direction != "blocked_by" || row.Relationship.Title != string(org)+" target" {
							t.Fatalf("direction or tenant leak: %+v", row)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if size == 50 {
				id := "wi_page_2_0"
				if _, err := admin.ExecContext(t.Context(), `UPDATE issues SET actor_principal_id='new_owner' WHERE organization_id=$1 AND project_id='prj_second' AND native_id=$2`, org, id); err != nil {
					t.Fatal(err)
				}
				check := func(deleted bool) {
					t.Helper()
					if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
						rows, err := r.(viewstore.RelationshipPageReader).RelationshipPageRecords(t.Context(), "prj_first", "wi_first_1", corestore.RelationshipCursor{}, 100, everything)
						if deleted && errors.Is(err, viewstore.ErrPagePending) {
							return nil
						}
						if err != nil {
							return err
						}
						found := false
						for _, row := range rows {
							if string(row.Relationship.RelatedWorkItemID) == id {
								found = true
								if !deleted && (row.Relationship.ActorPrincipalID == nil || *row.Relationship.ActorPrincipalID != "new_owner") {
									t.Error("projected target ownership remained stale")
								}
								if deleted && row.Relationship.Title != "" {
									t.Error("deleted target still discloses projected title")
								}
							}
						}
						if !deleted && !found {
							t.Error("authorization fixture target disappeared")
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				check(false)
				last, reporter := "wi_page_50_49", "page_reporter"
				if _, err := admin.ExecContext(t.Context(), `UPDATE issues SET actor_principal_id=$3 WHERE organization_id=$1 AND project_id='prj_second' AND native_id=$2`, org, last, reporter); err != nil {
					t.Fatal(err)
				}
				for _, test := range []struct {
					name       string
					visibility corestore.RelationshipVisibility
					want       []tracker.NativeWorkItemID
				}{
					{"reporter sees only their target past hidden rows", corestore.RelationshipVisibility{Projects: everything.Projects, Reporter: &reporter}, []tracker.NativeWorkItemID{tracker.NativeWorkItemID(last)}},
					{"empty reporter principal sees nothing", corestore.RelationshipVisibility{Projects: everything.Projects, Reporter: new("")}, nil},
					{"unauthorized target project", corestore.RelationshipVisibility{Projects: []tracker.ProjectID{"prj_first"}}, nil},
				} {
					if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
						rows, err := r.(viewstore.RelationshipPageReader).RelationshipPageRecords(t.Context(), "prj_first", "wi_first_1", corestore.RelationshipCursor{}, 1, test.visibility)
						if err != nil {
							return err
						}
						got := []tracker.NativeWorkItemID(nil)
						for _, row := range rows {
							got = append(got, row.Relationship.RelatedWorkItemID)
						}
						if !slices.Equal(got, test.want) {
							t.Errorf("%s: %s rows=%v, want %v", org, test.name, got, test.want)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := admin.ExecContext(t.Context(), `DELETE FROM issue_dependencies WHERE organization_id=$1 AND blocker_issue_id=(SELECT id FROM issues WHERE organization_id=$1 AND native_id=$2)`, org, id); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.ExecContext(t.Context(), `DELETE FROM issues WHERE organization_id=$1 AND project_id='prj_second' AND native_id=$2`, org, id); err != nil {
					t.Fatal(err)
				}
				check(true)
			}

		}
	}
}

func TestPublishRelationshipPagePropagationDoesNotDeadlockWithSetRelationship(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	const org = tracker.OrganizationID("org_first")
	pgstoretest.SeedTenantAccess(t, repository, org)
	pgstoretest.SeedRepository(t, repository, org)
	now := pgstoretest.HistoryAt()
	if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: org, ProjectID: "prj_first", WorkItemID: "wi_first_1", RelatedProjectID: "prj_first", RelatedWorkItemID: "wi_first_2", Type: "dependency"}, "add", now); err != nil {
			return err
		}
		return w.(viewstore.RelationshipPageWriter).QueueRelationshipPage(t.Context(), "prj_first", "wi_first_2", true)
	}); err != nil {
		t.Fatal(err)
	}
	var generation int64
	var sourceAt time.Time
	if err := admin.QueryRowContext(t.Context(), `SELECT generation,source_at FROM native_work_item_page_dirty WHERE organization_id=$1 AND project_id='prj_first' AND work_item_id='wi_first_2' AND record_id='wi_first_2' AND kind='relationships'`, org).Scan(&generation, &sourceAt); err != nil {
		t.Fatal(err)
	}
	var source corestore.RelationshipPage
	if err := repository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
		var err error
		source, err = r.Relationships(t.Context(), "prj_first", "wi_first_2", corestore.RelationshipCursor{}, corestore.MaxPageSize)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	records := make([]viewstore.RelationshipPageRecord, 0, len(source.Items))
	for _, relation := range source.Items {
		records = append(records, viewstore.RelationshipPageRecord{Relationship: relation, Identifier: string(relation.RelatedProjectID) + "#" + fmt.Sprint(relation.Number), WebURL: "https://example.test/issue"})
	}
	candidate := viewstore.PageCandidate{OrganizationID: org, ProjectID: "prj_first", WorkItemID: "wi_first_2", RecordID: "wi_first_2", Kind: "relationships", Generation: generation, SourceAt: sourceAt, Propagate: true}
	lockedFirst := make(chan struct{})
	releaseRemove := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRemove) }) }
	t.Cleanup(release)

	removeTask := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
		return repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.(viewstore.RelationshipPageWriter).QueueRelationshipPage(ctx, "prj_first", "wi_first_1", false); err != nil {
				return err
			}
			close(lockedFirst)
			select {
			case <-releaseRemove:
			case <-ctx.Done():
				return ctx.Err()
			}
			return w.SetRelationship(ctx, corestore.Relationship{OrganizationID: org, ProjectID: "prj_first", WorkItemID: "wi_first_1", RelatedProjectID: "prj_first", RelatedWorkItemID: "wi_first_2", Type: "dependency"}, "remove", now)
		})
	})
	pgstoretest.WaitRepositorySignal(t, lockedFirst)
	publishTask := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
		return repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
			return w.(viewstore.RelationshipPageWriter).PublishRelationshipPage(ctx, candidate, records, source.Next)
		})
	})
	testenv.WaitUntil(t, t.Context(), func() error {
		var waiting bool
		if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND cardinality(pg_blocking_pids(pid))>0 AND query LIKE '%native_work_item_page_dirty%')`).Scan(&waiting); err != nil {
			return err
		}
		if !waiting {
			return errors.New("waiting for publish task lock")
		}
		return nil
	})
	release()
	if err := removeTask.Wait(t); err != nil {
		t.Fatalf("SetRelationship failed: %v", err)
	}
	if err := publishTask.Wait(t); err != nil {
		t.Fatalf("PublishRelationshipPage failed: %v", err)
	}
}
