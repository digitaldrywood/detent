package executionrecords_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/diffbody"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttemptDiffBodyReferencesPreserveUnknownHistory(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedRepository(t, repository, organization)
		ref, _, err := attachment.PrepareArchive(string(organization), 1, strings.NewReader("[]"))
		if err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 2; index++ {
			err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				archive, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: organization, ID: "archive_example", Reference: ref, CreatedAt: pgstoretest.HistoryAt()})
				if err != nil {
					return err
				}
				item, err := w.WorkItem(t.Context(), "prj_first", tracker.NativeWorkItemID(fmt.Sprintf("wi_first_%d", index+1)))
				if err != nil {
					return err
				}
				return w.CreateAttemptDiff(t.Context(), leasestore.AttemptDiff{OrganizationID: organization, ID: fmt.Sprintf("diff_%d", index), AttemptID: fmt.Sprintf("attempt_%d", index), IssueID: item.ID, ProjectID: "prj_first", WorkItemID: item.NativeID, Generation: tracker.DiffGeneration{Source: "attempt", Seq: 1}, Producer: tracker.DiffProducer{Kind: "attempt", ID: "attempt", RunnerID: "runner", LeaseID: "lease", FencingToken: 1}, ArchiveID: archive.ID, CreatedAt: pgstoretest.HistoryAt()})
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		assertReference := func(project tracker.ProjectID, key string, wantReferenced, wantComplete bool) {
			t.Helper()
			err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				referenced, complete, err := r.AttemptDiffBodyReferenced(t.Context(), project, key)
				if err == nil && (referenced != wantReferenced || complete != wantComplete) {
					t.Errorf("reference=%v complete=%v, want %v %v", referenced, complete, wantReferenced, wantComplete)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		missing := diffbody.New(string(organization), "prj_first", "diff_missing", 0, "missing").Key
		assertReference("prj_first", missing, false, false)

		for _, test := range []struct{ name, key string }{
			{"empty", ""},
			{"foreign tenant", diffbody.New("org_other", "prj_first", "diff_example", 0, "example").Key},
			{"foreign project", diffbody.New(string(organization), "prj_second", "diff_example", 0, "example").Key},
			{"invalid digest", "orgs/" + string(organization) + "/attempt-diffs/prj_first/diff_example/0/invalid"},
			{"invalid position", diffbody.New(string(organization), "prj_first", "diff_example", -1, "example").Key},
		} {
			t.Run(string(organization)+"/"+test.name, func(t *testing.T) {
				err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
					return w.IndexAttemptDiffBodies(t.Context(), "prj_first", "diff_0", []string{test.key})
				})
				if !errors.Is(err, corestore.ErrInvalidPage) {
					t.Fatalf("invalid body key error=%v", err)
				}
			})
		}
		assertReference("prj_first", missing, false, false)
		err = repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			return w.IndexAttemptDiffBodies(t.Context(), "prj_second", "diff_0", nil)
		})
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("wrong project index error=%v", err)
		}
		for index := 0; index < 2; index++ {
			key := diffbody.New(string(organization), "prj_first", fmt.Sprintf("diff_external_%d", index), 0, "example").Key
			err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				return w.IndexAttemptDiffBodies(t.Context(), "prj_first", fmt.Sprintf("diff_%d", index), []string{key})
			})
			if err != nil {
				t.Fatal(err)
			}
			assertReference("prj_first", key, true, index == 1)
			assertReference("prj_second", key, false, true)
		}
		assertReference("prj_first", missing, false, true)
		assertReference("prj_first", diffbody.New("org_other", "prj_first", "diff_external_0", 0, "example").Key, false, true)
		if _, err := admin.ExecContext(t.Context(), "UPDATE attempt_diffs SET manifest_expired=true WHERE organization_id=$1 AND id=$2", organization, "diff_0"); err != nil {
			t.Fatal(err)
		}
		assertReference("prj_first", diffbody.New(string(organization), "prj_first", "diff_external_0", 0, "example").Key, false, true)
	}
}

func TestPruneSupersededAttemptDiffs(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	baseTime := pgstoretest.HistoryAt()
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedRepository(t, repository, organization)
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT (organization_id,name) DO NOTHING`, organization); err != nil {
			t.Fatal(err)
		}
		var itemID int64
		if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
			item, err := r.WorkItem(t.Context(), "prj_first", "wi_first_1")
			if err != nil {
				return err
			}
			itemID = item.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO machines (organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES ($1,'machine_first','host-first',1,'v0.0.0',$2,$2,$2)`, organization, baseTime); err != nil {
			t.Fatal(err)
		}
		for _, attempt := range []struct {
			id     string
			status string
		}{
			{"att_done", "succeeded"},
			{"att_running", "running"},
			{"att_interrupted", "interrupted"},
		} {
			var released any
			if attempt.status != "running" {
				released = baseTime
			}
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_attempt_runs (organization_id,run_id,issue_id) VALUES ($1,'run_'||$2,$3)`, organization, attempt.id, itemID); err != nil {
				t.Fatal(err)
			}
			var token int64
			if err := admin.QueryRowContext(t.Context(), `INSERT INTO leases (organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at) VALUES ($1,'lease_'||$2,$3,'machine_first','sess_'||$2,1,$4,$4,$5,$6) RETURNING fencing_token`, organization, attempt.id, itemID, baseTime, baseTime.Add(time.Hour), released).Scan(&token); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_attempts (organization_id,project_id,id,issue_id,lease_id,fencing_token,run_id,work_item_revision,dispatch_generation,status,sequence,payload_object_key,started_at,updated_at) VALUES ($1,'prj_first',$2,$3,'lease_'||$2,$4,'run_'||$2,1,1,$5,1,$1||'/payload/'||$2,$6,$6)`, organization, attempt.id, itemID, token, attempt.status, baseTime); err != nil {
				t.Fatal(err)
			}
		}
		seedDiff := func(id, attemptID string, seq int64, offset time.Duration, payload string) (string, int64) {
			t.Helper()
			ref, _, err := attachment.PrepareArchive(string(organization), 1, strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			bodyKey := diffbody.New(string(organization), "prj_first", id, 0, payload).Key
			err = repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.LockArchiveAccounting(t.Context()); err != nil {
					return err
				}
				archive, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: organization, ID: "archive_" + id, Reference: ref, CreatedAt: baseTime.Add(offset)})
				if err != nil {
					return err
				}
				if _, err := w.ChargeArchiveObject(t.Context(), archive.ID, math.MaxInt64); err != nil {
					return err
				}
				if err := w.AddArchiveOwner(t.Context(), artifactstore.ArchiveOwner{OrganizationID: organization, ArchiveID: archive.ID, Kind: "attempt-diff", ID: id, CreatedAt: baseTime.Add(offset)}); err != nil {
					return err
				}
				if err := w.CreateAttemptDiff(t.Context(), leasestore.AttemptDiff{
					OrganizationID: organization, ID: id, AttemptID: attemptID, IssueID: itemID, ProjectID: "prj_first", WorkItemID: "wi_first_1",
					Generation: tracker.DiffGeneration{Source: "attempt", Seq: seq},
					Producer:   tracker.DiffProducer{Kind: "attempt", ID: attemptID, RunnerID: "runner", LeaseID: tracker.LeaseID("lease_" + attemptID), FencingToken: 1},
					ArchiveID:  archive.ID, CreatedAt: baseTime.Add(offset),
				}); err != nil {
					return err
				}
				return w.IndexAttemptDiffBodies(t.Context(), "prj_first", id, []string{bodyKey})
			})
			if err != nil {
				t.Fatal(err)
			}
			return bodyKey, ref.CompressedSize
		}

		oldBodyKey, oldSize := seedDiff("diff_old", "att_done", 1, 0, `[{"path":"old.go"}]`)
		sameAttemptOldKey, sameAttemptOldSize := seedDiff("diff_running_1", "att_running", 1, time.Minute, `[{"path":"running1.go"}]`)
		latestBodyKey, latestSize := seedDiff("diff_running_2", "att_running", 2, 2*time.Minute, `[{"path":"running2.go"}]`)

		var beforeBytes int64
		if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			beforeBytes, err = r.CollaborationBytes(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}

		var candidates []string
		if err := repository.ReadTenant(t.Context(), organization, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			candidates, err = r.(leasestore.DiffExpiryReader).SupersededAttemptDiffCandidates(t.Context(), 100)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(candidates, []string{"diff_old", "diff_running_1"}) {
			t.Fatalf("org=%s candidates=%v, want [diff_old diff_running_1]", organization, candidates)
		}

		for _, id := range candidates {
			var pruned bool
			if err := repository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				var err error
				pruned, err = w.(leasestore.DiffExpiryWriter).PruneSupersededAttemptDiff(t.Context(), id)
				return err
			}); err != nil || !pruned {
				t.Fatalf("org=%s prune %s pruned=%v err=%v", organization, id, pruned, err)
			}
		}
		var prunedLatest bool
		if err := repository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
			var err error
			prunedLatest, err = w.(leasestore.DiffExpiryWriter).PruneSupersededAttemptDiff(t.Context(), "diff_running_2")
			return err
		}); err != nil || prunedLatest {
			t.Fatalf("org=%s prune diff_running_2 pruned=%v err=%v, want false", organization, prunedLatest, err)
		}

		var afterBytes int64
		if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			afterBytes, err = r.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			for _, check := range []struct {
				key  string
				want bool
			}{
				{oldBodyKey, false},
				{sameAttemptOldKey, false},
				{latestBodyKey, true},
			} {
				referenced, _, err := r.AttemptDiffBodyReferenced(t.Context(), "prj_first", check.key)
				if err != nil {
					return err
				}
				if referenced != check.want {
					t.Errorf("org=%s key=%s referenced=%v, want %v", organization, check.key, referenced, check.want)
				}
			}
			latest, err := r.LatestWorkItemAttemptDiff(t.Context(), "prj_first", "wi_first_1", "attempt")
			if err != nil {
				return err
			}
			if latest.ID != "diff_running_2" {
				t.Errorf("org=%s latest=%s, want diff_running_2", organization, latest.ID)
			}
			seq, err := r.LatestAttemptDiffSequence(t.Context(), "att_running", "attempt", "")
			if err != nil || seq != 2 {
				t.Errorf("org=%s latest seq=%d err=%v, want 2", organization, seq, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if want := beforeBytes - oldSize - sameAttemptOldSize; afterBytes != want || afterBytes < latestSize {
			t.Fatalf("org=%s collaboration_bytes=%d, want %d (reclaimed %d)", organization, afterBytes, want, oldSize+sameAttemptOldSize)
		}
	}
}
