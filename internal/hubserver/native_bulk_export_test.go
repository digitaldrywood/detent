package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type missingExportDetail struct {
	attachment.DetailStore
	key string
}

func (m missingExportDetail) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Key == m.key {
		return nil, artifact.ErrMissing
	}
	return m.DetailStore.ReadDetail(ctx, organization, ref)
}

type boundedExportDetail struct {
	attachment.DetailStore
	limit int64
	reads atomic.Int64
}

func (b *boundedExportDetail) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if b.reads.Add(1) > b.limit {
		return nil, context.DeadlineExceeded
	}
	return b.DetailStore.ReadDetail(ctx, organization, ref)
}

func TestPostgresBulkExport(t *testing.T) {
	t.Parallel()
	repository, f, owner, expected, _ := newPostgresExportLinkedFixture(t)
	t.Run("export", func(t *testing.T) {
		seen := map[tracker.NativeWorkItemID]bool{}
		cursor := ""
		for range 2 {
			response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?limit=1&cursor="+url.QueryEscape(cursor), nil)
			requireNativeStatus(t, response, http.StatusOK)
			var page operatortool.WorkBulkExportPage
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 {
				t.Fatalf("export items=%d", len(page.Items))
			}
			item := page.Items[0]
			if seen[item.WorkItemID] || expected[item.WorkItemID] != item.Title || len(item.Comments) != 1 || item.Comments[0].Body != item.Title+" discussion" {
				t.Fatalf("unexpected export: %+v", item)
			}
			seen[item.WorkItemID] = true
			cursor = page.NextCursor
		}
		if cursor != "" || len(seen) != 2 {
			t.Fatalf("pagination cursor=%q seen=%d", cursor, len(seen))
		}
	})
	t.Run("filters_and_access", func(t *testing.T) {
		for _, test := range []struct {
			query string
			count int
		}{{"state=Todo", 2}, {"state=Done", 0}, {"state=Todo&state=Done", 2}, {"label=missing", 0}, {"open=true", 2}, {"open=false", 0}, {"archived=true", 0}, {"archived=all", 2}} {
			response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?"+test.query, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var page operatortool.WorkBulkExportPage
			decodeHubResponse(t, response, &page)
			if len(page.Items) != test.count {
				t.Fatalf("query=%s count=%d want=%d", test.query, len(page.Items), test.count)
			}
		}
		response := f.request(t, owner, http.MethodGet, strings.Replace(f.base, string(f.project), "project_ungranted", 1)+"/work-items/export", nil)
		if response.Code == http.StatusOK {
			t.Fatal("export crossed project scope")
		}
		response = performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/export", "", nil)
		if response.Code == http.StatusOK {
			t.Fatal("unauthenticated export succeeded")
		}
	})
	t.Run("later_edit", func(t *testing.T) {
		for id := range expected {
			response := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(id), nil)
			requireNativeStatus(t, response, http.StatusOK)
			var before tracker.NativeIssue
			decodeHubResponse(t, response, &before)
			body := workItemRecordBody + "\nUpdated export body"
			response = f.request(t, owner, http.MethodPatch, f.base+"/work-items/"+string(id), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "edit-" + string(id)}, ExpectedRevision: before.Revision, Body: &body})
			requireNativeStatus(t, response, http.StatusOK)
			response = f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
			requireNativeStatus(t, response, http.StatusOK)
			var page operatortool.WorkBulkExportPage
			decodeHubResponse(t, response, &page)
			found := false
			for _, item := range page.Items {
				if item.WorkItemID == id {
					found = true
					if item.Body != body || item.Revision <= before.Revision {
						t.Fatal("export failed to expose later edit")
					}
				}
			}
			if !found {
				t.Fatal("edited issue missing from export")
			}
		}
	})
	t.Run("missing_comment_payload", func(t *testing.T) {
		var key string
		for id := range expected {
			if err := repository.ReadTenant(t.Context(), "org_security", corestore.Serving, func(r tenantstore.Reader) error {
				rows, err := r.Comments(t.Context(), f.project, id, 0, 1)
				if err != nil {
					return err
				}
				version, err := r.CollaborationVersion(t.Context(), rows[0].ID, rows[0].Revision)
				key = version.PayloadObjectKey
				return err
			}); err != nil {
				t.Fatal(err)
			}
			break
		}
		previous := f.service.config.RunDetails
		f.service.config.RunDetails = hubmaintenance.LimitDetails(missingExportDetail{DetailStore: previous, key: key})
		defer func() { f.service.config.RunDetails = previous }()
		response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
		requireNativeCode(t, response, http.StatusInternalServerError, "bulk_export_item_failed")
		if !strings.Contains(response.Body.String(), "work_item_id") || strings.Contains(response.Body.String(), "discussion") {
			t.Fatal("failure lost item identity or leaked discussion")
		}
		if !strings.Contains(response.Body.String(), "hydrate comments") {
			t.Fatalf("missing payload failure used wrong step label: %s", response.Body.String())
		}
	})

	t.Run("role_changed_during_hydration", func(t *testing.T) {
		var key string
		for id := range expected {
			if err := repository.ReadTenant(t.Context(), "org_security", corestore.Serving, func(r tenantstore.Reader) error {
				rows, err := r.Comments(t.Context(), f.project, id, 0, 1)
				if err != nil {
					return err
				}
				version, err := r.CollaborationVersion(t.Context(), rows[0].ID, rows[0].Revision)
				key = version.PayloadObjectKey
				return err
			}); err != nil {
				t.Fatal(err)
			}
			break
		}
		original := f.service.config.RunDetails
		defer func() { f.service.config.RunDetails = original }()
		changed := false
		f.service.config.RunDetails = &changeReadInterceptionStore{DetailStore: original, key: key, afterRead: func(ctx context.Context) error {
			return repository.WriteTenant(ctx, "org_security", corestore.Serving, func(w tenantstore.Writer) error {
				member, err := w.AccessMember(ctx, owner.identity.Subject)
				if err != nil {
					return err
				}
				member.Role = "reporter"
				changed = true
				return w.UpdateAccessMember(ctx, member)
			})
		}}
		defer func() {
			if err := repository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
				member, err := w.AccessMember(t.Context(), owner.identity.Subject)
				if err != nil {
					return err
				}
				member.Role = "owner"
				return w.UpdateAccessMember(t.Context(), member)
			}); err != nil {
				t.Error(err)
			}
		}()
		response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
		if !changed {
			t.Fatal("role hook did not run during comment version hydration")
		}
		if response.Code == http.StatusOK {
			t.Fatal("export accepted stale role during object hydration")
		}
		if !strings.Contains(response.Body.String(), "authorize item") {
			t.Fatalf("role revocation failure used wrong step label: %s", response.Body.String())
		}
	})
	t.Run("large_discussion", func(t *testing.T) {
		for id := range expected {
			for sequence := int64(2); sequence <= 202; sequence++ {
				body := "Stored discussion"
				if sequence == 202 {
					body = strings.Repeat("x", 9<<20)
				}
				seedExportComment(t, repository, f.service, f.project, id, sequence, body)
			}
		}
		seen := map[tracker.NativeWorkItemID]bool{}
		cursor := ""
		for range 2 {
			response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(cursor), nil)
			requireNativeStatus(t, response, http.StatusOK)
			var page operatortool.WorkBulkExportPage
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 || len(response.Body.Bytes()) > operatortool.WorkBulkExportMaxBytes {
				t.Fatalf("page items=%d bytes=%d", len(page.Items), response.Body.Len())
			}
			item := page.Items[0]
			if seen[item.WorkItemID] || len(item.Comments) != 202 || len(item.Comments[201].Body) != 9<<20 {
				t.Fatalf("incomplete discussion for %s", item.WorkItemID)
			}
			seen[item.WorkItemID] = true
			cursor = page.NextCursor
		}
		if cursor != "" || len(seen) != 2 {
			t.Fatal("byte-limited cursor lost an issue")
		}
	})
	t.Run("oversized_item", func(t *testing.T) {
		for id := range expected {
			seedExportComment(t, repository, f.service, f.project, id, 203, strings.Repeat("private", 2<<20))
		}
		response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
		requireNativeCode(t, response, http.StatusInternalServerError, "bulk_export_item_failed")
		if strings.Contains(response.Body.String(), "private") || !strings.Contains(response.Body.String(), "work_item_id") {
			t.Fatal("failure leaked content or lost item identity")
		}
	})

}

func seedExportComment(t *testing.T, repository tenantstore.Repository, service *Service, project tracker.ProjectID, item tracker.NativeWorkItemID, sequence int64, body string) {
	t.Helper()
	sequence += 1000
	now := service.config.Clock()
	comment := tracker.NativeComment{OrganizationID: "org_security", ProjectID: project, WorkItemID: item, ID: fmt.Sprintf("comment_%s_%d", item, sequence), Revision: 1, Sequence: sequence, Body: body, CreatedAt: now, UpdatedAt: now}
	raw, err := json.Marshal(comment)
	if err != nil {
		t.Fatal(err)
	}
	version, err := eventstore.NewContent(service.RunDetailStore()).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: comment.OrganizationID, ProjectID: project, WorkItemID: item, RecordID: comment.ID, Revision: 1}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), comment.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
			return err
		}
		_, err := w.CreateComment(t.Context(), corestore.Comment{OrganizationID: comment.OrganizationID, ProjectID: project, WorkItemID: item, ID: comment.ID, Revision: 1, Sequence: sequence, BodyObjectKey: version.PayloadObjectKey, CreatedAt: now, UpdatedAt: now})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func seedExportComments(t *testing.T, repository tenantstore.Repository, service *Service, project tracker.ProjectID, item tracker.NativeWorkItemID, count int) {
	t.Helper()
	now := service.config.Clock()
	content := eventstore.NewContent(service.RunDetailStore())
	const batchSize = 200
	for start := 2; start < 2+count; start += batchSize {
		end := min(start+batchSize, 2+count)
		versions := make([]eventstore.CollaborationVersion, 0, end-start)
		comments := make([]corestore.Comment, 0, end-start)
		for seq := start; seq < end; seq++ {
			sequence := int64(seq) + 1000
			comment := tracker.NativeComment{
				OrganizationID: "org_security",
				ProjectID:      project,
				WorkItemID:     item,
				ID:             fmt.Sprintf("comment_%s_%d", item, sequence),
				Revision:       1,
				Sequence:       sequence,
				Body:           fmt.Sprintf("Stored comment %d", seq),
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			raw, err := json.Marshal(comment)
			if err != nil {
				t.Fatal(err)
			}
			version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
				OrganizationID: comment.OrganizationID,
				ProjectID:      project,
				WorkItemID:     item,
				RecordID:       comment.ID,
				Revision:       1,
			}, raw)
			if err != nil {
				t.Fatal(err)
			}
			versions = append(versions, version)
			comments = append(comments, corestore.Comment{
				OrganizationID: comment.OrganizationID,
				ProjectID:      project,
				WorkItemID:     item,
				ID:             comment.ID,
				Revision:       1,
				Sequence:       sequence,
				BodyObjectKey:  version.PayloadObjectKey,
				CreatedAt:      now,
				UpdatedAt:      now,
			})
		}
		if err := repository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
			for i := range versions {
				if _, err := w.CreateCollaborationVersion(t.Context(), versions[i]); err != nil {
					return err
				}
				if _, err := w.CreateComment(t.Context(), comments[i]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresBulkExportOverThousandComments(t *testing.T) {
	t.Parallel()
	repository, f, owner, expected, _ := newPostgresExportLinkedFixture(t)
	var largeID, smallID tracker.NativeWorkItemID
	for id, name := range expected {
		if name == "first" {
			largeID = id
		} else {
			smallID = id
		}
	}
	const seededComments = 1005
	const totalLargeComments = seededComments + 1
	seedExportComments(t, repository, f.service, f.project, largeID, seededComments)

	previous := f.service.config.RunDetails
	bounded := &boundedExportDetail{DetailStore: previous, limit: 1000}
	f.service.config.RunDetails = hubmaintenance.LimitDetails(bounded)
	defer func() { f.service.config.RunDetails = previous }()

	response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
	requireNativeStatus(t, response, http.StatusOK)
	if response.Body.Len() > operatortool.WorkBulkExportMaxBytes {
		t.Fatalf("export bytes=%d exceeded %d", response.Body.Len(), operatortool.WorkBulkExportMaxBytes)
	}
	var page operatortool.WorkBulkExportPage
	decodeHubResponse(t, response, &page)
	if len(page.Items) != 2 {
		t.Fatalf("export items=%d want=2", len(page.Items))
	}
	byID := map[tracker.NativeWorkItemID]operatortool.WorkBulkExportItem{}
	for _, item := range page.Items {
		byID[item.WorkItemID] = item
	}
	small, ok := byID[smallID]
	if !ok || len(small.Comments) != 1 || small.CommentsTruncated || small.CommentsNextCursor != "" {
		t.Fatalf("small item unexpected: ok=%t comments=%d truncated=%t cursor=%q", ok, len(small.Comments), small.CommentsTruncated, small.CommentsNextCursor)
	}
	large, ok := byID[largeID]
	if !ok || len(large.Comments) == 0 {
		t.Fatalf("large item missing or empty comments: ok=%t comments=%d", ok, len(large.Comments))
	}
	seenIDs := map[string]bool{}
	lastSeq := int64(0)
	for _, comment := range large.Comments {
		if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
			t.Fatalf("duplicate or out-of-order comment %s seq=%d", comment.ID, comment.Sequence)
		}
		seenIDs[comment.ID] = true
		lastSeq = comment.Sequence
	}
	if len(large.Comments) < totalLargeComments {
		if !large.CommentsTruncated || large.CommentsNextCursor == "" {
			t.Fatalf("partial large item missing continuation cursor: comments=%d truncated=%t cursor=%q", len(large.Comments), large.CommentsTruncated, large.CommentsNextCursor)
		}
		f.service.config.RunDetails = previous
		cursor := large.CommentsNextCursor
		for cursor != "" {
			next := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(largeID)+"/comments?limit=200&cursor="+url.QueryEscape(cursor), nil)
			requireNativeStatus(t, next, http.StatusOK)
			var commentPage tracker.Page[tracker.NativeComment]
			decodeHubResponse(t, next, &commentPage)
			if len(commentPage.Items) == 0 {
				t.Fatalf("empty continuation page for cursor %q", cursor)
			}
			for _, comment := range commentPage.Items {
				if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
					t.Fatalf("duplicate or out-of-order continued comment %s seq=%d", comment.ID, comment.Sequence)
				}
				seenIDs[comment.ID] = true
				lastSeq = comment.Sequence
			}
			cursor = commentPage.NextCursor
		}
	}
	if len(seenIDs) != totalLargeComments {
		t.Fatalf("collected comments=%d want=%d", len(seenIDs), totalLargeComments)
	}
}
