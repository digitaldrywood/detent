package accessrecords_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentReferenceBound(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		t.Run(string(organization), func(t *testing.T) {
			pgstoretest.SeedTenantAccess(t, repository, organization)
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at) VALUES ($1,'prj_shared','attachment_shared','first','example.txt','text/plain',1,$2,$3)`, organization, strings.Repeat("a", 64), pgstoretest.HistoryAt()); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_comments (organization_id,id,project_id,work_item_id,sequence,body_object_key,actor_kind,actor_principal_id,source_key) SELECT $1,'comment_' || n,'prj_shared','wi_shared',n+1,$1 || '/body/' || n,'human','second','source_' || n FROM generate_series(1,201) AS n`, organization); err != nil {
				t.Fatal(err)
			}
			bind := func(comment string, retain bool) error {
				return repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
					return w.BindAttachment(t.Context(), attachmentstore.Reference{ProjectID: "prj_shared", AttachmentID: "attachment_shared", WorkItemID: "wi_shared", CommentID: comment, RetainWithWorkItem: retain})
				})
			}
			for n := 1; n <= 200; n++ {
				if err := bind(fmt.Sprintf("comment_%d", n), false); err != nil {
					t.Fatalf("reference %d: %v", n, err)
				}
			}
			for _, tc := range []struct {
				name, comment string
				retain        bool
				want          error
			}{
				{name: "reject 201st comment", comment: "comment_201", want: attachment.ErrInvalid},
				{name: "retry existing reference", comment: "comment_1"},
				{name: "retain existing reference", comment: "comment_1", retain: true},
				{name: "reject additional issue reference", want: attachment.ErrInvalid},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := bind(tc.comment, tc.retain); !errors.Is(err, tc.want) {
						t.Errorf("bind error = %v, want %v", err, tc.want)
					}
				})
			}
			if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				refs, err := r.AttachmentReferences(t.Context(), "prj_shared", "attachment_shared", 201)
				if err != nil {
					return err
				}
				if len(refs) != 200 {
					t.Errorf("attachment has %d references; metadata read bound is 200", len(refs))
				}
				for _, ref := range refs {
					if ref.CommentID == "comment_1" && !ref.RetainWithWorkItem {
						t.Error("existing reference retention was not updated")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAttachmentObjectLookupProtectsTenantHistory(t *testing.T) {
	t.Parallel()
	r, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	keys := map[tracker.OrganizationID]string{}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedRepository(t, r, org)
		f := pgstoretest.SeedHistory(t, r, org, "lookup")
		keys[org] = f.Event.PayloadObjectKey
	}
	for org, key := range keys {
		if err := r.ReadTenant(t.Context(), org, corestore.Serving, func(reader tenantstore.Reader) error {
			for other, candidate := range keys {
				exists, err := reader.AttachmentObjectExists(t.Context(), "", candidate)
				if err != nil {
					return err
				}
				if exists != (other == org) {
					t.Errorf("history object ownership: tenant=%s object tenant=%s exists=%v", org, other, exists)
				}
			}
			orphan := strings.Replace(key, key[len(key)-64:], strings.Repeat("0", 64), 1)
			batch := make([]string, attachment.ReferenceBatchSize)
			for i := range batch {
				batch[i] = orphan
			}
			batch[0], batch[1] = keys["org_first"], keys["org_second"]
			results, err := reader.ReferencedAttachmentObjects(t.Context(), batch)
			if err != nil {
				return err
			}
			if len(results) != len(batch) {
				t.Fatalf("got %d results for %d keys", len(results), len(batch))
			}
			for i, exists := range results {
				if exists != (batch[i] == key) {
					t.Errorf("tenant %s: reference result at %d = %v", org, i, exists)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAttachmentObjectLookupProtectsProjectSettingsKeys(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	r, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	orgs := []tracker.OrganizationID{"org_first", "org_second"}
	for _, org := range orgs {
		pgstoretest.SeedTenantAccess(t, r, org)
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO project_settings (organization_id,project_id) VALUES ($1,'prj_shared')`, org); err != nil {
			t.Fatalf("seed project_settings for %s: %v", org, err)
		}
	}

	cases := []struct {
		name   string
		column string
		update string
		clear  string
	}{
		{
			name:   "model_key",
			column: "model_key",
			update: `UPDATE project_settings SET model_key=$2 WHERE organization_id=$1 AND project_id='prj_shared'`,
			clear:  `UPDATE project_settings SET model_key='' WHERE organization_id=$1 AND project_id='prj_shared'`,
		},
		{
			name:   "workflow_key",
			column: "workflow_key",
			update: `UPDATE project_settings SET workflow_key=$2 WHERE organization_id=$1 AND project_id='prj_shared'`,
			clear:  `UPDATE project_settings SET workflow_key='' WHERE organization_id=$1 AND project_id='prj_shared'`,
		},
		{
			name:   "icon_image_key",
			column: "icon_image_key",
			update: `UPDATE project_settings SET icon_image_key=$2 WHERE organization_id=$1 AND project_id='prj_shared'`,
			clear:  `UPDATE project_settings SET icon_image_key='' WHERE organization_id=$1 AND project_id='prj_shared'`,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := map[tracker.OrganizationID]string{}
			for j, org := range orgs {
				digest := fmt.Sprintf("%02x%s", i*16+j+1, strings.Repeat("a", 62))
				key := fmt.Sprintf("orgs/%s/blobs/sha256/%s/%s", org, digest[:2], digest)
				keys[org] = key
				res, err := admin.ExecContext(t.Context(), tc.update, org, key)
				if err != nil {
					t.Fatalf("set %s for %s: %v", tc.column, org, err)
				}
				if rows, err := res.RowsAffected(); err != nil || rows != 1 {
					t.Fatalf("set %s for %s affected %d rows (err=%v), want 1", tc.column, org, rows, err)
				}
			}

			check := func(org tracker.OrganizationID, key string, want bool) {
				t.Helper()
				if err := r.ReadTenant(t.Context(), org, corestore.Serving, func(reader tenantstore.Reader) error {
					exists, err := reader.AttachmentObjectExists(t.Context(), "", key)
					if err != nil {
						return err
					}
					if exists != want {
						t.Errorf("AttachmentObjectExists(%s, %s) = %v, want %v", org, key, exists, want)
					}
					batch, err := reader.ReferencedAttachmentObjects(t.Context(), []string{key, ""})
					if err != nil {
						return err
					}
					if len(batch) != 2 || batch[0] != want || batch[1] {
						t.Errorf("ReferencedAttachmentObjects(%s) = %v, want [%v false]", org, batch, want)
					}
					external, err := reader.(conversationstore.AttachmentReader).ExternalAttachmentObjectReferenced(t.Context(), key)
					if err != nil {
						return err
					}
					if external != want {
						t.Errorf("ExternalAttachmentObjectReferenced(%s, %s) = %v, want %v", org, key, external, want)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}

			for _, org := range orgs {
				other := orgs[1]
				if org == orgs[1] {
					other = orgs[0]
				}
				check(org, keys[org], true)
				check(org, keys[other], false)
			}

			if _, err := admin.ExecContext(t.Context(), tc.clear, orgs[0]); err != nil {
				t.Fatalf("clear %s for %s: %v", tc.column, orgs[0], err)
			}
			check(orgs[0], keys[orgs[0]], false)
			check(orgs[1], keys[orgs[1]], true)

			if _, err := admin.ExecContext(t.Context(), tc.clear, orgs[1]); err != nil {
				t.Fatalf("clear %s for %s: %v", tc.column, orgs[1], err)
			}
			check(orgs[1], keys[orgs[1]], false)
		})
	}
}

func TestAttachmentObjectsExistBatchesTenantScopedIDs(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	r, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	now := pgstoretest.HistoryAt()
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedTenantAccess(t, r, org)
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at,deleted_at,object_deleted_at) VALUES
			 ($1,'prj_shared',$2,'first','live.txt','text/plain',1,$4,$5,NULL,NULL),
			 ($1,'prj_shared',$3,'first','deleted.txt','text/plain',1,$4,$5,$5,$5)`,
			org, "att_live_"+string(org), "att_deleted_"+string(org), strings.Repeat("a", 64), now,
		); err != nil {
			t.Fatal(err)
		}
	}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		other := tracker.OrganizationID("org_second")
		if org == "org_second" {
			other = "org_first"
		}
		if err := r.ReadTenant(t.Context(), org, corestore.Serving, func(reader tenantstore.Reader) error {
			batch := []string{
				"att_live_" + string(org),
				"att_deleted_" + string(org),
				"att_live_" + string(other),
				"att_missing",
				"att_live_" + string(org),
			}
			got, err := reader.AttachmentObjectsExist(t.Context(), batch)
			if err != nil {
				return err
			}
			want := []bool{true, false, false, false, true}
			if len(got) != len(want) {
				t.Fatalf("%s: got %d results, want %d", org, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("%s: index %d (%s) = %v, want %v", org, i, batch[i], got[i], want[i])
				}
			}
			if _, err := reader.AttachmentObjectsExist(t.Context(), nil); !errors.Is(err, attachment.ErrInvalid) {
				t.Errorf("%s: empty batch err = %v, want %v", org, err, attachment.ErrInvalid)
			}
			oversized := make([]string, attachment.ReferenceBatchSize+1)
			for i := range oversized {
				oversized[i] = fmt.Sprintf("att_%08x", i)
			}
			if _, err := reader.AttachmentObjectsExist(t.Context(), oversized); !errors.Is(err, attachment.ErrInvalid) {
				t.Errorf("%s: oversized batch err = %v, want %v", org, err, attachment.ErrInvalid)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAttachmentReferencesFollowTheirSourceText(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		t.Run(string(organization), func(t *testing.T) {
			pgstoretest.SeedTenantAccess(t, repository, organization)
			for _, id := range []string{"att_edit", "att_shared", "att_retained", "att_late"} {
				if _, err := admin.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at) VALUES ($1,'prj_shared',$2,'first','example.png','image/png',1,$3,$4)`, organization, id, strings.Repeat("a", 64), pgstoretest.HistoryAt()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_comments (organization_id,id,project_id,work_item_id,sequence,body_object_key,actor_kind,actor_principal_id,source_key) VALUES ($1,'comment_peer','prj_shared','wi_shared',900,$1 || '/body/peer','human','second','source_peer')`, organization); err != nil {
				t.Fatal(err)
			}
			write := func(update func(w tenantstore.Writer) error) error {
				return repository.WriteTenant(t.Context(), organization, corestore.Serving, update)
			}
			replace := func(previous, current []string) error {
				return write(func(w tenantstore.Writer) error {
					return w.ReplaceAttachmentReferences(t.Context(), "prj_shared", "wi_shared", "", previous, current)
				})
			}
			bound := func(id string) []string {
				t.Helper()
				var sources []string
				if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
					refs, err := r.AttachmentReferences(t.Context(), "prj_shared", id, 10)
					for _, ref := range refs {
						sources = append(sources, fmt.Sprintf("%s/%s/%t", ref.WorkItemID, ref.CommentID, ref.RetainWithWorkItem))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return sources
			}
			if err := write(func(w tenantstore.Writer) error {
				if err := w.BindAttachment(t.Context(), attachmentstore.Reference{ProjectID: "prj_shared", AttachmentID: "att_shared", WorkItemID: "wi_shared", CommentID: "comment_peer"}); err != nil {
					return err
				}
				return w.BindAttachment(t.Context(), attachmentstore.Reference{ProjectID: "prj_shared", AttachmentID: "att_retained", WorkItemID: "wi_shared", RetainWithWorkItem: true})
			}); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				name              string
				previous, current []string
				deleteFirst       string
				wantErr           error
				check             string
				want              []string
			}{
				{name: "edit adds a readable attachment", current: []string{"att_edit", "att_edit"}, check: "att_edit", want: []string{"wi_shared//false"}},
				{name: "replayed edit keeps one binding", previous: []string{"att_edit"}, current: []string{"att_edit"}, check: "att_edit", want: []string{"wi_shared//false"}},
				{name: "unchanged reference survives deletion without new access", previous: []string{"att_edit"}, current: []string{"att_edit"}, deleteFirst: "att_edit", check: "att_edit", want: []string{"wi_shared//false"}},
				{name: "removal unbinds only this source", previous: []string{"att_shared"}, current: nil, check: "att_shared", want: []string{"wi_shared/comment_peer/false"}},
				{name: "removal keeps explicit retention", previous: []string{"att_retained"}, current: nil, check: "att_retained", want: []string{"wi_shared//true"}},
				{name: "removing a deleted reference unbinds it", previous: []string{"att_edit"}, current: nil, check: "att_edit", want: nil},
				{name: "re-adding after deletion is refused", current: []string{"att_edit"}, wantErr: corestore.ErrNotFound, check: "att_edit", want: nil},
				{name: "deletion between preparation and commit is refused", current: []string{"att_late"}, deleteFirst: "att_late", wantErr: corestore.ErrNotFound, check: "att_late", want: nil},
			} {
				if step.deleteFirst != "" {
					if _, err := admin.ExecContext(t.Context(), `UPDATE attachments SET deleted_at=$3 WHERE organization_id=$1 AND project_id='prj_shared' AND id=$2`, organization, step.deleteFirst, pgstoretest.HistoryAt()); err != nil {
						t.Fatal(err)
					}
				}
				if err := replace(step.previous, step.current); !errors.Is(err, step.wantErr) {
					t.Fatalf("%s: error=%v want %v", step.name, err, step.wantErr)
				}
				if got := bound(step.check); fmt.Sprint(got) != fmt.Sprint(step.want) {
					t.Fatalf("%s: bindings=%v want %v", step.name, got, step.want)
				}
			}
			var deleted int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM attachments WHERE organization_id=$1 AND id IN ('att_shared','att_retained') AND deleted_at IS NOT NULL`, organization).Scan(&deleted); err != nil || deleted != 0 {
				t.Fatalf("unbinding deleted attachment rows=%d error=%v", deleted, err)
			}
		})
	}
}

func TestDetailStoreReclaimsOnlyUnreferencedExpiredObjects(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := start
	store := repository.DetailStore(func() time.Time { return now })
	organizations := []tracker.OrganizationID{"org_reclaim_first", "org_reclaim_second"}
	type objects struct{ referenced, abandoned, touched, recent attachment.ArchiveReference }
	stored := map[tracker.OrganizationID]*objects{}
	put := func(org tracker.OrganizationID, body string) attachment.ArchiveReference {
		t.Helper()
		ref, err := store.StoreDetail(t.Context(), string(org), []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	present := func(org tracker.OrganizationID, ref attachment.ArchiveReference) bool {
		t.Helper()
		var count int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM hub_detail_objects WHERE organization_id=$1 AND object_key=$2`, org, ref.Key).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count == 1
	}
	for _, org := range organizations {
		if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), Slug: string(org), CreatedAt: start})
		}); err != nil {
			t.Fatal(err)
		}
		set := &objects{referenced: put(org, `{"kind":"referenced"}`), abandoned: put(org, `{"kind":"abandoned"}`), touched: put(org, `{"kind":"touched"}`)}
		ref := set.referenced
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO archive_objects(organization_id,id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,created_at) VALUES($1,'archive_reclaim',$2,$3,$4,$5,$6,$7,$8,$9,$10)`, org, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, start); err != nil {
			t.Fatal(err)
		}
		stored[org] = set
	}
	now = start.Add(8 * 24 * time.Hour)
	for _, org := range organizations {
		stored[org].recent = put(org, `{"kind":"recent"}`)
		if touched := put(org, `{"kind":"touched"}`); touched != stored[org].touched {
			t.Fatalf("re-store changed reference: %+v", touched)
		}
	}
	cutoff := now.Add(-7 * 24 * time.Hour)
	reclaimed, err := store.Reclaim(t.Context(), organizations[0], cutoff)
	if err != nil || reclaimed != 1 {
		t.Fatalf("first reclaim=%d err=%v", reclaimed, err)
	}
	first, second := stored[organizations[0]], stored[organizations[1]]
	if present(organizations[0], first.abandoned) || !present(organizations[0], first.referenced) || !present(organizations[0], first.touched) || !present(organizations[0], first.recent) {
		t.Fatal("reclaim removed a referenced, re-stored or recent object, or kept the abandoned one")
	}
	if !present(organizations[1], second.abandoned) {
		t.Fatal("reclaim of one organization removed another organization's object")
	}
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM archive_objects WHERE organization_id=$1 AND id='archive_reclaim'`, organizations[0]); err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := store.Reclaim(t.Context(), organizations[0], cutoff); err != nil || reclaimed != 1 || present(organizations[0], first.referenced) {
		t.Fatalf("expired reference kept its bytes: reclaimed=%d err=%v", reclaimed, err)
	}
	budget := postgres.DetailReclaimPage * postgres.DetailReclaimPages
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO hub_detail_objects(organization_id,object_key,sha256,compressed_bytes,content_bytes,content,created_at)
SELECT $1,'orgs/'||$1||'/blobs/sha256/aa/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),1,1,'\x00'::bytea,$2 FROM generate_series(1,$3::int) AS n`, organizations[1], start, budget+1); err != nil {
		t.Fatal(err)
	}
	firstPass, err := store.Reclaim(t.Context(), organizations[1], cutoff)
	if err != nil || firstPass == 0 || firstPass > budget {
		t.Fatalf("first bounded reclaim=%d err=%v, want 1..%d", firstPass, err, budget)
	}
	if secondPass, err := store.Reclaim(t.Context(), organizations[1], cutoff); err != nil || firstPass+secondPass != budget+2 {
		t.Fatalf("continued reclaim=%d+%d err=%v, want %d abandoned objects", firstPass, secondPass, err, budget+2)
	}
	if !present(organizations[1], second.referenced) || !present(organizations[1], second.touched) || !present(organizations[1], second.recent) {
		t.Fatal("bounded reclaim removed a live object")
	}
}

func TestExpireAttachmentAfterExpiringRetentionTTL(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	createdAt := pgstoretest.HistoryAt()
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		t.Run(string(organization), func(t *testing.T) {
			pgstoretest.SeedTenantAccess(t, repository, organization)
			for _, row := range []struct {
				id             string
				retentionClass string
			}{
				{"att_expiring_bound", "expiring"},
				{"att_work_item_bound", "work_item"},
			} {
				if _, err := admin.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at,work_item_id,retention_class) VALUES ($1,'prj_shared',$2,'first','shot.png','image/png',128,$3,$4,'wi_shared',$5)`, organization, row.id, strings.Repeat("a", 64), createdAt, row.retentionClass); err != nil {
					t.Fatal(err)
				}
			}

			beforeTTL := createdAt.Add(attachment.ExpiringRetentionTTL - time.Hour)
			var earlyCandidates []attachmentstore.Record
			if err := repository.ReadTenant(t.Context(), organization, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				earlyCandidates, err = r.(attachmentstore.ExpiryReader).AttachmentDeletionCandidates(t.Context(), beforeTTL.Add(-attachment.OrphanTTL), time.Time{}, 100)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(earlyCandidates) != 0 {
				t.Fatalf("before TTL candidates=%d, want 0", len(earlyCandidates))
			}

			afterTTL := createdAt.Add(attachment.ExpiringRetentionTTL + time.Hour)
			var dueCandidates []attachmentstore.Record
			if err := repository.ReadTenant(t.Context(), organization, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				dueCandidates, err = r.(attachmentstore.ExpiryReader).AttachmentDeletionCandidates(t.Context(), afterTTL.Add(-attachment.OrphanTTL), time.Time{}, 100)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(dueCandidates) != 1 || dueCandidates[0].Metadata.ID != "att_expiring_bound" {
				t.Fatalf("after TTL candidates=%+v, want [att_expiring_bound]", dueCandidates)
			}

			var expiredBound, expiredWorkItem bool
			if err := repository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				var err error
				expiredBound, err = w.(attachmentstore.ExpiryWriter).ExpireAttachment(t.Context(), "prj_shared", "att_expiring_bound", afterTTL.Add(-attachment.OrphanTTL), afterTTL)
				if err != nil {
					return err
				}
				expiredWorkItem, err = w.(attachmentstore.ExpiryWriter).ExpireAttachment(t.Context(), "prj_shared", "att_work_item_bound", afterTTL.Add(-attachment.OrphanTTL), afterTTL)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if !expiredBound || expiredWorkItem {
				t.Fatalf("expiredBound=%v expiredWorkItem=%v, want true false", expiredBound, expiredWorkItem)
			}
		})
	}
}

func TestLatestAttachmentEvidenceOrderAndLimit(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	baseTime := pgstoretest.HistoryAt()
	sha := strings.Repeat("a", 64)

	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		t.Run(string(organization), func(t *testing.T) {
			pgstoretest.SeedTenantAccess(t, repository, organization)
			for i := 1; i <= 205; i++ {
				createdAt := baseTime.Add(time.Duration(i) * time.Second)
				if i == 204 {
					createdAt = baseTime.Add(203 * time.Second)
				}
				id := fmt.Sprintf("att_%032x", i)
				if _, err := admin.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at,work_item_id,evidence_attempt_id,evidence_caption) VALUES ($1,'prj_shared',$2,'first','screen.png','image/png',64,$3,$4,'wi_shared','attempt_1',$5)`, organization, id, sha, createdAt, fmt.Sprintf("capture %d", i)); err != nil {
					t.Fatal(err)
				}
			}

			if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				if _, err := r.LatestAttachmentEvidence(t.Context(), "prj_shared", "wi_shared", "attempt_1", 0); !errors.Is(err, corestore.ErrInvalidPage) {
					t.Fatalf("limit 0 error = %v, want %v", err, corestore.ErrInvalidPage)
				}
				if _, err := r.LatestAttachmentEvidence(t.Context(), "prj_shared", "wi_shared", "attempt_1", 202); !errors.Is(err, corestore.ErrInvalidPage) {
					t.Fatalf("limit 202 error = %v, want %v", err, corestore.ErrInvalidPage)
				}
				latest, err := r.LatestAttachmentEvidence(t.Context(), "prj_shared", "wi_shared", "attempt_1", 63)
				if err != nil {
					return err
				}
				if len(latest) != 63 {
					t.Fatalf("len(latest) = %d, want 63", len(latest))
				}
				if latest[0].Metadata.ID != fmt.Sprintf("att_%032x", 205) {
					t.Fatalf("latest[0] = %q, want capture 205", latest[0].Metadata.ID)
				}
				if latest[1].Metadata.ID != fmt.Sprintf("att_%032x", 204) || latest[2].Metadata.ID != fmt.Sprintf("att_%032x", 203) {
					t.Fatalf("tied timestamps order = [%q, %q], want [204, 203] by id DESC", latest[1].Metadata.ID, latest[2].Metadata.ID)
				}
				if latest[62].Metadata.ID != fmt.Sprintf("att_%032x", 143) {
					t.Fatalf("latest[62] = %q, want capture 143", latest[62].Metadata.ID)
				}
				asc, err := r.AttachmentEvidence(t.Context(), "prj_shared", "wi_shared", "attempt_1", 200)
				if err != nil {
					return err
				}
				if len(asc) != 200 || asc[0].Metadata.ID != fmt.Sprintf("att_%032x", 1) || asc[199].Metadata.ID != fmt.Sprintf("att_%032x", 200) {
					t.Fatalf("ascending AttachmentEvidence changed: len=%d first=%q last=%q", len(asc), asc[0].Metadata.ID, asc[len(asc)-1].Metadata.ID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			concurrentID := fmt.Sprintf("att_%032x", 206)
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at,work_item_id,evidence_attempt_id,evidence_caption) VALUES ($1,'prj_shared',$2,'first','screen.png','image/png',64,$3,$4,'wi_shared','attempt_1','capture 206')`, organization, concurrentID, sha, baseTime.Add(206*time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				latest, err := r.LatestAttachmentEvidence(t.Context(), "prj_shared", "wi_shared", "attempt_1", 63)
				if err != nil {
					return err
				}
				if len(latest) != 63 || latest[0].Metadata.ID != concurrentID {
					t.Fatalf("latest after 206th upload = len %d first %q, want %q", len(latest), latest[0].Metadata.ID, concurrentID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
