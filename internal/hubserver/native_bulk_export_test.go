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
			seedExportComment(t, repository, f.service, f.project, id, 203, strings.Repeat("private", 3<<20))
		}
		response := f.request(t, owner, http.MethodGet, f.base+"/work-items/export", nil)
		requireNativeStatus(t, response, http.StatusOK)
		if strings.Contains(response.Body.String(), "private") {
			t.Fatal("initial prefix leaked oversized comment content")
		}
		var page operatortool.WorkBulkExportPage
		decodeHubResponse(t, response, &page)
		if len(page.Items) != 1 || !page.Items[0].CommentsTruncated || page.Items[0].CommentsNextCursor == "" {
			t.Fatalf("expected truncated prefix before oversized comment: items=%d", len(page.Items))
		}
		continued := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(page.Items[0].CommentsNextCursor), nil)
		requireNativeCode(t, continued, http.StatusInternalServerError, "bulk_export_item_failed")
		if strings.Contains(continued.Body.String(), "private") || !strings.Contains(continued.Body.String(), "work_item_id") {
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
	seedExportCommentsWithPadding(t, repository, service, project, item, count, "")
}

func seedExportCommentsWithPadding(t *testing.T, repository tenantstore.Repository, service *Service, project tracker.ProjectID, item tracker.NativeWorkItemID, count int, padding string) {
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
			body := fmt.Sprintf("Stored comment %d", seq)
			if padding != "" {
				body += " " + padding
			}
			comment := tracker.NativeComment{
				OrganizationID: "org_security",
				ProjectID:      project,
				WorkItemID:     item,
				ID:             fmt.Sprintf("comment_%s_%d", item, sequence),
				Revision:       1,
				Sequence:       sequence,
				Body:           body,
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

func TestPostgresBulkExportLargeCommentBeyondCutoff(t *testing.T) {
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
	const prefixSmall = 405
	seedExportComments(t, repository, f.service, f.project, largeID, prefixSmall)
	largeBody := strings.Repeat("L", 9<<20)
	largeSeq := int64(2 + prefixSmall)
	seedExportComment(t, repository, f.service, f.project, largeID, largeSeq, largeBody)
	const trailingSmall = 5
	for i := int64(1); i <= trailingSmall; i++ {
		seedExportComment(t, repository, f.service, f.project, largeID, largeSeq+i, fmt.Sprintf("Trailing comment %d", i))
	}
	const totalLargeComments = 1 + prefixSmall + 1 + trailingSmall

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
	if small, ok := byID[smallID]; !ok || len(small.Comments) != 1 || small.CommentsTruncated {
		t.Fatalf("small item unexpected: ok=%t comments=%d truncated=%t", ok, len(small.Comments), small.CommentsTruncated)
	}
	large, ok := byID[largeID]
	if !ok || !large.CommentsTruncated || large.CommentsNextCursor == "" {
		t.Fatalf("large item expected truncated prefix: ok=%t comments=%d truncated=%t cursor=%q", ok, len(large.Comments), large.CommentsTruncated, large.CommentsNextCursor)
	}
	seenIDs := map[string]bool{}
	lastSeq := int64(0)
	for _, comment := range large.Comments {
		if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
			t.Fatalf("duplicate or out-of-order prefix comment %s seq=%d", comment.ID, comment.Sequence)
		}
		seenIDs[comment.ID] = true
		lastSeq = comment.Sequence
	}

	commentCursor := large.CommentsNextCursor
	for {
		next := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(largeID)+"/comments?limit=200&cursor="+url.QueryEscape(commentCursor), nil)
		if next.Code == http.StatusUnprocessableEntity {
			if body := next.Body.String(); !strings.Contains(body, "single comment") || !strings.Contains(body, operatortool.WorkBulkExport) {
				t.Fatalf("work_comments oversized response missing fallback guidance: %s", body)
			}
			break
		}
		requireNativeStatus(t, next, http.StatusOK)
		if next.Body.Len() > operatortool.MaxResultBytes {
			t.Fatalf("work_comments bytes=%d exceeded %d", next.Body.Len(), operatortool.MaxResultBytes)
		}
		var commentPage tracker.Page[tracker.NativeComment]
		decodeHubResponse(t, next, &commentPage)
		for _, comment := range commentPage.Items {
			if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
				t.Fatalf("duplicate or out-of-order comment %s seq=%d", comment.ID, comment.Sequence)
			}
			seenIDs[comment.ID] = true
			lastSeq = comment.Sequence
		}
		if commentPage.NextCursor == "" {
			t.Fatal("work_comments finished without encountering the 9 MiB comment")
		}
		commentCursor = commentPage.NextCursor
	}

	continued := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(commentCursor), nil)
	requireNativeStatus(t, continued, http.StatusOK)
	if continued.Body.Len() > operatortool.WorkBulkExportMaxBytes {
		t.Fatalf("continued export bytes=%d exceeded %d", continued.Body.Len(), operatortool.WorkBulkExportMaxBytes)
	}
	var continuedPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, continued, &continuedPage)
	if len(continuedPage.Items) != 1 || continuedPage.Items[0].WorkItemID != largeID {
		t.Fatalf("continued export items=%d want 1 for %s", len(continuedPage.Items), largeID)
	}
	foundLarge := false
	for _, comment := range continuedPage.Items[0].Comments {
		if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
			t.Fatalf("duplicate or out-of-order continued comment %s seq=%d", comment.ID, comment.Sequence)
		}
		seenIDs[comment.ID] = true
		lastSeq = comment.Sequence
		if comment.Body == largeBody {
			foundLarge = true
		}
	}
	if !foundLarge || continuedPage.Items[0].CommentsTruncated || continuedPage.Items[0].CommentsNextCursor != "" {
		t.Fatalf("continued export incomplete: foundLarge=%t truncated=%t cursor=%q", foundLarge, continuedPage.Items[0].CommentsTruncated, continuedPage.Items[0].CommentsNextCursor)
	}
	if len(seenIDs) != totalLargeComments {
		t.Fatalf("collected comments=%d want=%d", len(seenIDs), totalLargeComments)
	}

	direct := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(large.CommentsNextCursor), nil)
	requireNativeStatus(t, direct, http.StatusOK)
	if direct.Body.Len() > operatortool.WorkBulkExportMaxBytes {
		t.Fatalf("direct continuation bytes=%d exceeded %d", direct.Body.Len(), operatortool.WorkBulkExportMaxBytes)
	}
	var directPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, direct, &directPage)
	directFound := false
	for _, comment := range directPage.Items[0].Comments {
		if comment.Body == largeBody {
			directFound = true
		}
	}
	if !directFound {
		t.Fatal("direct bulk export continuation omitted 9 MiB comment")
	}

	crossProject := f.request(t, owner, http.MethodGet, strings.Replace(f.base, string(f.project), "project_ungranted", 1)+"/work-items/export?cursor="+url.QueryEscape(commentCursor), nil)
	if crossProject.Code == http.StatusOK {
		t.Fatal("comment continuation cursor crossed project scope")
	}

	newestFirst := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(largeID)+"/comments?direction=newest&limit=5", nil)
	requireNativeStatus(t, newestFirst, http.StatusOK)
	var newestFirstPage tracker.Page[tracker.NativeComment]
	decodeHubResponse(t, newestFirst, &newestFirstPage)
	if len(newestFirstPage.Items) != 5 || newestFirstPage.NextCursor == "" {
		t.Fatalf("newest direction first page unexpected: items=%d cursor=%q", len(newestFirstPage.Items), newestFirstPage.NextCursor)
	}
	newestOversized := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(largeID)+"/comments?direction=newest&limit=5&cursor="+url.QueryEscape(newestFirstPage.NextCursor), nil)
	requireNativeStatus(t, newestOversized, http.StatusUnprocessableEntity)
	newestExport := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(newestFirstPage.NextCursor), nil)
	requireNativeStatus(t, newestExport, http.StatusOK)
	var newestExportPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, newestExport, &newestExportPage)
	if len(newestExportPage.Items) != 1 || len(newestExportPage.Items[0].Comments) < 2 || newestExportPage.Items[0].Comments[0].Body != largeBody {
		t.Fatalf("newest direction continuation unexpected: items=%d comments=%d", len(newestExportPage.Items), len(newestExportPage.Items[0].Comments))
	}
	prevNewestSeq := newestFirstPage.Items[len(newestFirstPage.Items)-1].Sequence
	for _, comment := range newestExportPage.Items[0].Comments {
		if comment.Sequence >= prevNewestSeq {
			t.Fatalf("newest direction continuation not descending: prev=%d got=%d", prevNewestSeq, comment.Sequence)
		}
		prevNewestSeq = comment.Sequence
	}

	oldestFirst := f.request(t, owner, http.MethodGet, f.base+"/work-items/"+string(largeID)+"/comments?direction=oldest&limit=200", nil)
	requireNativeStatus(t, oldestFirst, http.StatusOK)
	var oldestFirstPage tracker.Page[tracker.NativeComment]
	decodeHubResponse(t, oldestFirst, &oldestFirstPage)
	if len(oldestFirstPage.Items) != 200 || oldestFirstPage.NextCursor == "" {
		t.Fatalf("oldest direction first page unexpected: items=%d cursor=%q", len(oldestFirstPage.Items), oldestFirstPage.NextCursor)
	}
	oldestExport := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(oldestFirstPage.NextCursor), nil)
	requireNativeStatus(t, oldestExport, http.StatusOK)
	var oldestExportPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, oldestExport, &oldestExportPage)
	if len(oldestExportPage.Items) != 1 || len(oldestExportPage.Items[0].Comments) == 0 {
		t.Fatalf("oldest direction continuation unexpected: items=%d", len(oldestExportPage.Items))
	}
	prevOldestSeq := oldestFirstPage.Items[len(oldestFirstPage.Items)-1].Sequence
	for _, comment := range oldestExportPage.Items[0].Comments {
		if comment.Sequence <= prevOldestSeq {
			t.Fatalf("oldest direction continuation not ascending: prev=%d got=%d", prevOldestSeq, comment.Sequence)
		}
		prevOldestSeq = comment.Sequence
	}

	secondLargeBody := strings.Repeat("M", 9<<20)
	seedExportComment(t, repository, f.service, f.project, largeID, largeSeq+trailingSmall+1, secondLargeBody)
	splitFirst := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(commentCursor), nil)
	requireNativeStatus(t, splitFirst, http.StatusOK)
	if splitFirst.Body.Len() > operatortool.WorkBulkExportMaxBytes {
		t.Fatalf("split first bytes=%d exceeded %d", splitFirst.Body.Len(), operatortool.WorkBulkExportMaxBytes)
	}
	var splitFirstPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, splitFirst, &splitFirstPage)
	if len(splitFirstPage.Items) != 1 || !splitFirstPage.Items[0].CommentsTruncated || splitFirstPage.Items[0].CommentsNextCursor == "" {
		t.Fatalf("back-to-back large comments did not paginate within budget: items=%d truncated=%t cursor=%q", len(splitFirstPage.Items), splitFirstPage.Items[0].CommentsTruncated, splitFirstPage.Items[0].CommentsNextCursor)
	}
	splitSecond := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(splitFirstPage.Items[0].CommentsNextCursor), nil)
	requireNativeStatus(t, splitSecond, http.StatusOK)
	if splitSecond.Body.Len() > operatortool.WorkBulkExportMaxBytes {
		t.Fatalf("split second bytes=%d exceeded %d", splitSecond.Body.Len(), operatortool.WorkBulkExportMaxBytes)
	}
	var splitSecondPage operatortool.WorkBulkExportPage
	decodeHubResponse(t, splitSecond, &splitSecondPage)
	if len(splitSecondPage.Items) != 1 || len(splitSecondPage.Items[0].Comments) != 1 || splitSecondPage.Items[0].Comments[0].Body != secondLargeBody || splitSecondPage.Items[0].CommentsTruncated {
		t.Fatalf("second 9 MiB comment continuation unexpected: items=%d comments=%d truncated=%t", len(splitSecondPage.Items), len(splitSecondPage.Items[0].Comments), splitSecondPage.Items[0].CommentsTruncated)
	}
}

func TestPostgresBulkExportInitialByteExhaustion(t *testing.T) {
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
	const seededComments = 360
	const totalLargeComments = seededComments + 1
	seedExportCommentsWithPadding(t, repository, f.service, f.project, largeID, seededComments, strings.Repeat("b", 60<<10))

	seenItems := map[tracker.NativeWorkItemID]operatortool.WorkBulkExportItem{}
	pageCursor := ""
	for {
		path := f.base + "/work-items/export"
		if pageCursor != "" {
			path += "?cursor=" + url.QueryEscape(pageCursor)
		}
		response := f.request(t, owner, http.MethodGet, path, nil)
		requireNativeStatus(t, response, http.StatusOK)
		if response.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("export bytes=%d exceeded %d", response.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var page operatortool.WorkBulkExportPage
		decodeHubResponse(t, response, &page)
		if len(page.Items) == 0 {
			t.Fatal("export returned empty page")
		}
		for _, item := range page.Items {
			seenItems[item.WorkItemID] = item
		}
		if !page.Truncated || page.NextCursor == "" {
			break
		}
		pageCursor = page.NextCursor
	}
	if len(seenItems) != 2 {
		t.Fatalf("exported items=%d want=2", len(seenItems))
	}
	small := seenItems[smallID]
	if len(small.Comments) != 1 || small.CommentsTruncated || small.CommentsNextCursor != "" {
		t.Fatalf("small item unexpected: comments=%d truncated=%t cursor=%q", len(small.Comments), small.CommentsTruncated, small.CommentsNextCursor)
	}
	large := seenItems[largeID]
	if !large.CommentsTruncated || large.CommentsNextCursor == "" || len(large.Comments) <= corestore.MaxPageSize || len(large.Comments) >= totalLargeComments {
		t.Fatalf("large item initial byte exhaustion unexpected: comments=%d truncated=%t cursor=%q", len(large.Comments), large.CommentsTruncated, large.CommentsNextCursor)
	}
	seenIDs := map[string]bool{}
	lastSeq := int64(0)
	for _, comment := range large.Comments {
		if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
			t.Fatalf("duplicate or out-of-order prefix comment %s seq=%d", comment.ID, comment.Sequence)
		}
		seenIDs[comment.ID] = true
		lastSeq = comment.Sequence
	}
	commentCursor := large.CommentsNextCursor
	for commentCursor != "" {
		next := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(commentCursor), nil)
		requireNativeStatus(t, next, http.StatusOK)
		if next.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("continued export bytes=%d exceeded %d", next.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var continuedPage operatortool.WorkBulkExportPage
		decodeHubResponse(t, next, &continuedPage)
		if len(continuedPage.Items) != 1 || continuedPage.Items[0].WorkItemID != largeID || len(continuedPage.Items[0].Comments) == 0 {
			t.Fatalf("continued export unexpected: items=%d", len(continuedPage.Items))
		}
		for _, comment := range continuedPage.Items[0].Comments {
			if seenIDs[comment.ID] || comment.Sequence <= lastSeq {
				t.Fatalf("duplicate or out-of-order continued comment %s seq=%d", comment.ID, comment.Sequence)
			}
			seenIDs[comment.ID] = true
			lastSeq = comment.Sequence
		}
		commentCursor = continuedPage.Items[0].CommentsNextCursor
	}
	if len(seenIDs) != totalLargeComments {
		t.Fatalf("collected comments=%d want=%d", len(seenIDs), totalLargeComments)
	}

	t.Run("single_comment_near_budget", func(t *testing.T) {
		create := f.request(t, owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "single-comment-boundary-base"},
			Title:    "boundary",
			Body:     workItemRecordBody,
			State:    "Done",
			Labels:   []string{"boundary-single-base"},
		})
		requireNativeStatus(t, create, http.StatusOK)
		var baseIssue tracker.NativeIssue
		decodeHubResponse(t, create, &baseIssue)
		seedExportComment(t, repository, f.service, f.project, baseIssue.WorkItemID, 1, "")

		baselineResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?label=boundary-single-base", nil)
		requireNativeStatus(t, baselineResp, http.StatusOK)
		var baselinePage operatortool.WorkBulkExportPage
		decodeHubResponse(t, baselineResp, &baselinePage)
		if len(baselinePage.Items) != 1 || len(baselinePage.Items[0].Comments) != 1 {
			t.Fatalf("baseline export unexpected: items=%d", len(baselinePage.Items))
		}

		createExact := f.request(t, owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "single-comment-boundary-exact"},
			Title:    "boundary",
			Body:     workItemRecordBody,
			State:    "Done",
			Labels:   []string{"boundary-single-exact"},
		})
		requireNativeStatus(t, createExact, http.StatusOK)
		var exactIssue tracker.NativeIssue
		decodeHubResponse(t, createExact, &exactIssue)

		targetBodyLen := operatortool.WorkBulkExportMaxBytes - baselineResp.Body.Len() - 900
		if targetBodyLen <= 0 {
			t.Fatalf("invalid target body length: %d", targetBodyLen)
		}
		exactBody := strings.Repeat("z", targetBodyLen)
		trailingBody := strings.Repeat("k", 1<<10)
		seedExportComment(t, repository, f.service, f.project, exactIssue.WorkItemID, 1, exactBody)
		seedExportComment(t, repository, f.service, f.project, exactIssue.WorkItemID, 2, trailingBody)

		exactResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?label=boundary-single-exact", nil)
		requireNativeStatus(t, exactResp, http.StatusOK)
		if exactResp.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("boundary export bytes=%d exceeded %d", exactResp.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var exactPage operatortool.WorkBulkExportPage
		decodeHubResponse(t, exactResp, &exactPage)
		if len(exactPage.Items) != 1 || exactPage.Items[0].WorkItemID != exactIssue.WorkItemID {
			t.Fatalf("boundary export items=%d want 1 for %s", len(exactPage.Items), exactIssue.WorkItemID)
		}
		got := exactPage.Items[0]
		if len(got.Comments) != 1 || got.Comments[0].Body != exactBody || !got.CommentsTruncated || got.CommentsNextCursor == "" {
			t.Fatalf("boundary single comment unexpected: comments=%d bodyLen=%d want=%d truncated=%t cursor=%q", len(got.Comments), len(got.Comments[0].Body), len(exactBody), got.CommentsTruncated, got.CommentsNextCursor)
		}

		contResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(got.CommentsNextCursor), nil)
		requireNativeStatus(t, contResp, http.StatusOK)
		if contResp.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("boundary continuation bytes=%d exceeded %d", contResp.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var contPage operatortool.WorkBulkExportPage
		decodeHubResponse(t, contResp, &contPage)
		if len(contPage.Items) != 1 || contPage.Items[0].WorkItemID != exactIssue.WorkItemID {
			t.Fatalf("boundary continuation items=%d want 1 for %s", len(contPage.Items), exactIssue.WorkItemID)
		}
		contItem := contPage.Items[0]
		if len(contItem.Comments) != 1 || contItem.Comments[0].Body != trailingBody || contItem.CommentsTruncated || contItem.CommentsNextCursor != "" {
			t.Fatalf("boundary continuation unexpected: comments=%d truncated=%t cursor=%q", len(contItem.Comments), contItem.CommentsTruncated, contItem.CommentsNextCursor)
		}
	})

	t.Run("truncated_metadata_trims_to_budget", func(t *testing.T) {
		create := f.request(t, owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "truncated-metadata-base"},
			Title:    "trim-boundary",
			Body:     workItemRecordBody,
			State:    "Done",
			Labels:   []string{"boundary-trim-base"},
		})
		requireNativeStatus(t, create, http.StatusOK)
		var baseIssue tracker.NativeIssue
		decodeHubResponse(t, create, &baseIssue)

		halfBody := strings.Repeat("a", 8<<20)
		seedExportComment(t, repository, f.service, f.project, baseIssue.WorkItemID, 1, halfBody)
		seedExportComment(t, repository, f.service, f.project, baseIssue.WorkItemID, 2, "")
		baselineResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?label=boundary-trim-base", nil)
		requireNativeStatus(t, baselineResp, http.StatusOK)
		var baselinePage operatortool.WorkBulkExportPage
		decodeHubResponse(t, baselineResp, &baselinePage)

		createTrim := f.request(t, owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "truncated-metadata-exact"},
			Title:    "trim-boundary",
			Body:     workItemRecordBody,
			State:    "Done",
			Labels:   []string{"boundary-trim-exact"},
		})
		requireNativeStatus(t, createTrim, http.StatusOK)
		var trimIssue tracker.NativeIssue
		decodeHubResponse(t, createTrim, &trimIssue)

		secondLen := operatortool.WorkBulkExportMaxBytes - baselineResp.Body.Len() - 128
		if secondLen <= 0 {
			t.Fatalf("invalid second comment length: %d", secondLen)
		}
		secondBody := strings.Repeat("b", secondLen)
		thirdBody := "third comment after trim"
		seedExportComment(t, repository, f.service, f.project, trimIssue.WorkItemID, 1, halfBody)
		seedExportComment(t, repository, f.service, f.project, trimIssue.WorkItemID, 2, secondBody)
		seedExportComment(t, repository, f.service, f.project, trimIssue.WorkItemID, 3, thirdBody)

		firstResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?label=boundary-trim-exact", nil)
		requireNativeStatus(t, firstResp, http.StatusOK)
		if firstResp.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("trimmed export bytes=%d exceeded %d", firstResp.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var firstPage operatortool.WorkBulkExportPage
		decodeHubResponse(t, firstResp, &firstPage)
		if len(firstPage.Items) != 1 || !firstPage.Items[0].CommentsTruncated || firstPage.Items[0].CommentsNextCursor == "" || len(firstPage.Items[0].Comments) != 1 {
			t.Fatalf("expected 1 trimmed comment with cursor: items=%d comments=%d truncated=%t cursor=%q", len(firstPage.Items), len(firstPage.Items[0].Comments), firstPage.Items[0].CommentsTruncated, firstPage.Items[0].CommentsNextCursor)
		}
		if firstPage.Items[0].Comments[0].Body != halfBody {
			t.Fatal("first comment body mismatch")
		}

		contResp := f.request(t, owner, http.MethodGet, f.base+"/work-items/export?cursor="+url.QueryEscape(firstPage.Items[0].CommentsNextCursor), nil)
		requireNativeStatus(t, contResp, http.StatusOK)
		if contResp.Body.Len() > operatortool.WorkBulkExportMaxBytes {
			t.Fatalf("continued export bytes=%d exceeded %d", contResp.Body.Len(), operatortool.WorkBulkExportMaxBytes)
		}
		var contPage operatortool.WorkBulkExportPage
		decodeHubResponse(t, contResp, &contPage)
		if len(contPage.Items) != 1 || contPage.Items[0].CommentsTruncated || len(contPage.Items[0].Comments) != 2 {
			t.Fatalf("expected remaining 2 comments: items=%d comments=%d truncated=%t", len(contPage.Items), len(contPage.Items[0].Comments), contPage.Items[0].CommentsTruncated)
		}
		if contPage.Items[0].Comments[0].Body != secondBody || contPage.Items[0].Comments[1].Body != thirdBody {
			t.Fatal("continued comment bodies mismatch")
		}
	})
}
