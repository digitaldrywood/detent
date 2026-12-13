package conversation_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventbroker"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/orgsettings"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type sseFrame struct {
	ID, Event, Data string
}

func readSSEFrame(reader *bufio.Reader) (sseFrame, error) {
	var frame sseFrame
	var data []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && (frame.ID != "" || frame.Event != "" || len(data) > 0) {
				frame.Data = strings.Join(data, "\n")
				return frame, nil
			}
			return sseFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.ID != "" || frame.Event != "" || len(data) > 0 {
				frame.Data = strings.Join(data, "\n")
				return frame, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			frame.ID = value
		case "event":
			frame.Event = value
		case "data":
			data = append(data, value)
		}
	}
}

func uploadConversationAttachmentHTTP(t *testing.T, handler http.Handler, base, token, id, name, media string, content []byte) conversation.AttachmentUpload {
	t.Helper()
	response := postConversationAttachment(t, handler, base, token, id, name, media, content, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var upload conversation.AttachmentUpload
	hubfixture.Decode(t, response, &upload)
	return upload
}

func postHostedConversationAttachment(t *testing.T, hosted *hubfixture.Hosted, user hubfixture.HostedUser, base, id, name, media string, content []byte, key string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if name != "" {
		header := make(map[string][]string)
		header["Content-Disposition"] = []string{`form-data; name="file"; filename="` + name + `"`}
		if media != "" {
			header["Content-Type"] = []string{media}
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if key != "" {
		if err := writer.WriteField("idempotency_key", key); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, base+"/conversations/"+id+"/attachments", bytes.NewReader(body.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.AddCookie(&http.Cookie{Name: hubfixture.HostedCookie, Value: user.Token})
	request.Header.Set("X-CSRF-Token", hubfixture.HostedCSRF(user.Token))
	response := httptest.NewRecorder()
	hosted.Handler().ServeHTTP(response, request)
	return response
}

func newAttachmentServer(repository tenantstore.Repository, objects attachment.ArchiveContentStore, org tracker.OrganizationID, clock func() time.Time) *conversations.Server {
	broker := eventbroker.New("attachments")
	service := &conversations.ConversationService{
		Store:       &conversations.ConversationStore{Contents: objects},
		Broker:      broker,
		Coordinator: quietPublicationCoordinator{},
	}
	service.Server = conversations.NewServer(conversations.Deps{
		Config: func() conversations.Config {
			return conversations.Config{TenantRepository: repository, Now: clock}
		},
		Broker: broker,
		Ready:  func() bool { return true },
		Authorization: hubscope.Authorization{
			Access: func(ctx context.Context, reader accessstore.Reader, scope hubscope.NativeScope, write bool) error {
				if write && scope.Credential.ID != "" {
					cred, err := reader.AccessCredential(ctx, scope.Credential.ID)
					if err != nil {
						return err
					}
					if cred.KeyScope == "read" {
						return &hubapi.NativeError{Status: http.StatusForbidden, Code: "forbidden", Message: "read-only credential"}
					}
				}
				return nil
			},
			WorkItem: func(_ context.Context, _ accessstore.Reader, _ hubscope.NativeScope) error { return nil },
		},
		ArchiveContext:  func(ctx context.Context, _ hubauth.Input, _ bool) context.Context { return ctx },
		AttachmentQuota: func(context.Context, tenantstore.Reader) (int64, error) { return 1 << 30, nil },
		WithArchive:     func(_ context.Context, raw []byte) ([]byte, error) { return raw, nil },
		Organization:    func() string { return string(org) },
		Conversations:   func() *conversations.ConversationService { return service },
	})
	return service.Server
}

func TestConversationAttachmentPostgresHTTP(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	h := hubfixture.Open(t, hubfixture.Config{
		Conversation: &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: objects},
	})
	repository, admin := h.Repository, h.Admin
	type fixture struct {
		org             tracker.OrganizationID
		project         tracker.ProjectID
		id, other, base string
	}
	fixtures := []fixture{}
	for i := range 2 {
		org := tracker.OrganizationID(fmt.Sprintf("org_attachment_%d", i))
		hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: org, Name: "Example", Slug: fmt.Sprintf("example-%d", i)})
		now := time.Now().UTC()
		hubfixture.SeedAdmin(t, repository, org, h.AdminToken(), now)
		f := fixture{org: org, project: tracker.ProjectID(fmt.Sprintf("project_attachment_%d", i)), id: conversation.NewConversationID(), other: conversation.NewConversationID()}
		f.base = fmt.Sprintf("/api/v2/organizations/%s/projects/%s", f.org, f.project)
		if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.org, ID: f.project, Name: "Example", Slug: "example", Profile: "native", CreatedAt: now}, States: hubfixture.States()}); err != nil {
				return err
			}
			for _, id := range []string{f.id, f.other} {
				if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: f.org, ProjectID: f.project, ID: id, OwnerPrincipalID: hubfixture.AdminCredentialID, Origin: conversations.ConversationOriginUser, Title: "Example", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, Revision: 1, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now}, Preferences: conversation.DefaultPreferences(), CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT(organization_id,name) DO UPDATE SET value=0`, f.org); err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, f)
	}
	for _, f := range fixtures {
		t.Run(string(f.org)+"_delete_retains_blob_charges", func(t *testing.T) {
			retainObjects := &conversationContentFixture{}
			plans := hostedplans.PilotPlans()
			plans.Plans[0].Allowances["collaboration_bytes"] = 1 << 20
			cfg := hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider())
			cfg.Hosted.OrganizationID = string(f.org)
			cfg.Hosted.Plans = &plans
			cfg.Conversation = &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: retainObjects}
			hosted := hubfixture.OpenHosted(t, cfg)
			project := hosted.SeedProject(t, f.project, "Example")
			base := hubfixture.ProjectBase(f.org, project.ID)
			owner := hosted.User(t, "retain-owner", "owner", "owner@example.test", "", "")
			hosted.Grant(t, owner, project.ID, true, false)
			createResp := hosted.Request(t, owner, http.MethodPost, base+"/conversations", conversations.ConversationCreateRequest{Key: hubapi.NewID("create"), Title: "Example"})
			hubfixture.RequireStatus(t, createResp, http.StatusCreated)
			var createdResp conversations.ConversationCreatedResponse
			hubfixture.Decode(t, createResp, &createdResp)
			created := createdResp.Conversation
			var baseCollab, baseArchive int64
			if err := hosted.Repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				baseCollab, err = r.CollaborationBytes(t.Context())
				if err != nil {
					return err
				}
				baseArchive, err = r.ArchiveBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := hosted.Repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
				assignment, err := w.BillingAssignment(t.Context())
				if err != nil {
					return err
				}
				plan, err := w.BillingPlan(t.Context(), assignment.Base)
				if err != nil {
					return err
				}
				plan.Allowances["collaboration_bytes"] = baseCollab + 36
				return w.ReplaceBillingPlan(t.Context(), plan)
			}); err != nil {
				t.Fatal(err)
			}
			want := baseCollab
			charged := map[string]bool{}
			var objects []conversationstore.ContentObject
			for _, cycle := range []int{0, 0, 0, 1} {
				payload := []byte(fmt.Sprintf("retained payload %d", cycle))
				uploadResp := postHostedConversationAttachment(t, hosted, owner, base, created.ID, "retained.txt", "text/plain", payload, hubapi.NewID("idem"))
				hubfixture.RequireStatus(t, uploadResp, http.StatusCreated)
				var upload conversation.AttachmentUpload
				hubfixture.Decode(t, uploadResp, &upload)
				if !charged[string(payload)] {
					charged[string(payload)] = true
					want += int64(len(payload))
				}
				var object conversationstore.ContentObject
				var archive int64
				if err := hosted.Repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
					a, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), project.ID, created.ID, upload.ID)
					if err != nil {
						return err
					}
					object, err = r.ConversationContent(t.Context(), a.ContentID)
					if err != nil {
						return err
					}
					archive, err = r.ArchiveBytes(t.Context())
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if cycle == 0 && len(objects) == 0 || cycle == 1 {
					objects = append(objects, object)
				}
				hubfixture.RequireStatus(t, hosted.Request(t, owner, http.MethodDelete, upload.URL, nil), http.StatusNoContent)
				hubfixture.RequireStatus(t, hosted.Request(t, owner, http.MethodGet, upload.URL, nil), http.StatusNotFound)
				hubfixture.RequireStatus(t, hosted.Request(t, owner, http.MethodDelete, upload.URL, nil), http.StatusNotFound)
				if stored, err := retainObjects.ReadContent(t.Context(), string(f.org), object.Reference); err != nil || !bytes.Equal(stored, payload) {
					t.Fatalf("retained blob = %q, %v", stored, err)
				}
				if err := hosted.Repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
					used, err := r.CollaborationBytes(t.Context())
					if err != nil {
						return err
					}
					if used != want {
						t.Errorf("retained blobs charged %d bytes, want %d", used, want)
					}
					stored, err := r.ArchiveBytes(t.Context())
					if err == nil && stored != archive {
						t.Errorf("retained archive charged %d bytes, want %d", stored, archive)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			response := postHostedConversationAttachment(t, hosted, owner, base, created.ID, "overflow.txt", "text/plain", []byte("overflow"), "overflow")
			hubfixture.RequireStatus(t, response, http.StatusTooManyRequests)

			sweepNow := time.Now().UTC()
			sweeper := newConversationSweeperWithContents(hosted.Repository, f.org, func() time.Time { return sweepNow }, retainObjects)
			retainObjects.setFail(true)
			if swept, err := sweeper.SweepAttachments(t.Context()); err == nil || swept != 0 {
				t.Fatalf("failed blob delete sweep = %d, %v; want 0 and error", swept, err)
			}
			retainObjects.setFail(false)
			hubfixture.RequireStatus(t, postHostedConversationAttachment(t, hosted, owner, base, created.ID, "overflow.txt", "text/plain", []byte("overflow"), "overflow-still-full"), http.StatusTooManyRequests)

			sweepNow = sweepNow.Add(conversationstore.AttachmentReclaimLease)
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 2 {
				t.Fatalf("reclaim sweep = %d, %v; want 2", swept, err)
			}
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("replayed reclaim sweep = %d, %v; want 0", swept, err)
			}
			for _, object := range objects {
				if _, err := retainObjects.ReadContent(t.Context(), string(f.org), object.Reference); err == nil {
					t.Fatalf("reclaimed blob %s remained readable", object.Reference.Key)
				}
			}
			if err := hosted.Repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				used, err := r.CollaborationBytes(t.Context())
				if err == nil && used != baseCollab {
					t.Errorf("post-reclaim collaboration bytes = %d, want %d", used, baseCollab)
				}
				stored, err := r.ArchiveBytes(t.Context())
				if err == nil && stored != baseArchive {
					t.Errorf("post-reclaim archive bytes = %d, want %d", stored, baseArchive)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, postHostedConversationAttachment(t, hosted, owner, base, created.ID, "overflow.txt", "text/plain", []byte("overflow"), "overflow-after-reclaim"), http.StatusCreated)
		})
	}
	for _, f := range fixtures {
		t.Run(string(f.org)+"_duplicate_records_bounded", func(t *testing.T) {
			payload := []byte("duplicate record " + string(f.org))
			size := int64(len(payload))
			var start int64
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				start, err = r.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			state := func(want int64, ids map[string][2]int) {
				t.Helper()
				if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
					used, err := r.CollaborationBytes(t.Context())
					if err == nil && used != start+want {
						t.Errorf("duplicate records charged %d bytes, want %d", used-start, want)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				for id, counts := range ids {
					var rows, owners int
					if err := admin.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM conversation_attachments WHERE organization_id=$1 AND id=$2),(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='conversation-attachment' AND owner_id=$2)`, f.org, id).Scan(&rows, &owners); err != nil {
						t.Fatal(err)
					}
					if rows != counts[0] || owners != counts[1] {
						t.Errorf("attachment %s rows=%d owners=%d, want %v", id, rows, owners, counts)
					}
				}
			}
			var uploads []conversation.AttachmentUpload
			for range 3 {
				uploads = append(uploads, uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.id, "duplicate.txt", "text/plain", payload))
			}
			state(3*size, map[string][2]int{uploads[0].ID: {1, 1}, uploads[1].ID: {1, 1}, uploads[2].ID: {1, 1}})
			for _, upload := range uploads {
				hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNoContent)
				hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNotFound)
			}
			state(size, map[string][2]int{uploads[0].ID: {0, 0}, uploads[1].ID: {0, 0}, uploads[2].ID: {1, 1}})
			expired := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.id, "expired.txt", "text/plain", payload)
			state(2*size, map[string][2]int{expired.ID: {1, 1}})
			if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET expires_at=$3 WHERE organization_id=$1 AND id=$2`, f.org, expired.ID, time.Now().UTC().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			if swept, err := newConversationSweeper(repository, f.org, h.Config.Clock).SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("sweep = %d, %v; want 1", swept, err)
			}
			state(size, map[string][2]int{expired.ID: {0, 0}, uploads[2].ID: {1, 1}})
			if response := postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "retained.txt", "text/plain", payload, "retained"); response.Code != http.StatusCreated {
				t.Fatalf("upload after reclaim status = %d", response.Code)
			}
			state(2*size, nil)
			historical := []byte("historical duplicate " + string(f.org))
			var backlog []conversation.AttachmentUpload
			for range 20 {
				backlog = append(backlog, uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "historical.txt", "text/plain", historical))
			}
			if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET collaboration_bytes=0 WHERE organization_id=$1 AND conversation_id=$2 AND name='historical.txt'`, f.org, f.other); err != nil {
				t.Fatal(err)
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				start, err = r.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			charged := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "charged.txt", "text/plain", historical)
			hsize := int64(len(historical))
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, charged.URL, h.AdminToken(), nil), http.StatusNoContent)
			state(hsize, map[string][2]int{charged.ID: {1, 1}})
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, backlog[0].URL, h.AdminToken(), nil), http.StatusNoContent)
			state(hsize, map[string][2]int{charged.ID: {1, 1}, backlog[0].ID: {0, 0}, backlog[1].ID: {1, 1}})

			historicalZero := []byte("historical zero-only duplicate " + string(f.org))
			zeroA := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "historical-zero-a.txt", "text/plain", historicalZero)
			zeroB := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "historical-zero-b.txt", "text/plain", historicalZero)
			var zeroObj conversationstore.ContentObject
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				a, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), f.project, f.other, zeroA.ID)
				if err != nil {
					return err
				}
				zeroObj, err = r.ConversationContent(t.Context(), a.ContentID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			// Drain any earlier soft-deleted rows before asserting the zero-charge pair leaves collaboration_bytes unchanged.
			if _, err := newConversationSweeperWithContents(repository, f.org, h.Config.Clock, objects).SweepAttachments(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET collaboration_bytes=0,deleted_at=$4 WHERE organization_id=$1 AND id IN ($2,$3)`, f.org, zeroA.ID, zeroB.ID, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			var beforeZeroCollab int64
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				beforeZeroCollab, err = r.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if swept, err := newConversationSweeperWithContents(repository, f.org, h.Config.Clock, objects).SweepAttachments(t.Context()); err != nil || swept != 2 {
				t.Fatalf("historical zero duplicate sweep = %d, %v; want 2", swept, err)
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				used, err := r.CollaborationBytes(t.Context())
				if err == nil && used != beforeZeroCollab {
					t.Errorf("historical zero duplicate sweep changed collaboration bytes: got %d, want %d", used, beforeZeroCollab)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var zeroRows, zeroOwners, zeroArchives int
			if err := admin.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM conversation_attachments WHERE organization_id=$1 AND id IN ($2,$3)),(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$4),(SELECT count(*) FROM archive_objects WHERE organization_id=$1 AND id=$4)`, f.org, zeroA.ID, zeroB.ID, zeroObj.ArchiveID).Scan(&zeroRows, &zeroOwners, &zeroArchives); err != nil {
				t.Fatal(err)
			}
			if zeroRows != 0 || zeroOwners != 0 || zeroArchives != 0 {
				t.Fatalf("historical zero duplicate remaining = (rows=%d, owners=%d, archives=%d); want (0,0,0)", zeroRows, zeroOwners, zeroArchives)
			}
			if _, err := objects.ReadContent(t.Context(), string(f.org), zeroObj.Reference); err == nil {
				t.Fatal("historical zero duplicate blob remained readable")
			}
		})
	}
	for _, f := range fixtures {
		t.Run(string(f.org)+"_delete_downgrade", func(t *testing.T) {
			payload := []byte("current write authority")
			upload := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload)
			var originalScope string
			var collaboration, archive int64
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				credential, err := r.AccessCredential(t.Context(), hubfixture.AdminCredentialID)
				if err != nil {
					return err
				}
				originalScope = credential.KeyScope
				collaboration, err = r.CollaborationBytes(t.Context())
				if err != nil {
					return err
				}
				archive, err = r.ArchiveBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), hubapi.DefaultCleanupBudget)
				defer cancel()
				if _, err := admin.ExecContext(cleanup, `UPDATE api_tokens SET operator_key_scope=$2 WHERE organization_id=$1 AND id=$3`, f.org, originalScope, hubfixture.AdminCredentialID); err != nil {
					t.Error(err)
				}
			})
			fired := false
			counter := &attachmentWriteProbe{Repository: repository, beforeWrite: func() error {
				fired = true
				_, err := admin.ExecContext(t.Context(), `UPDATE api_tokens SET operator_key_scope='read' WHERE organization_id=$1 AND id=$2`, f.org, hubfixture.AdminCredentialID)
				return err
			}}
			scope := hubscope.NativeScope{Organization: f.org, Project: f.project, Credential: hubapi.APICredential{ID: hubfixture.AdminCredentialID, Hash: apikey.HashToken(h.AdminToken()), Scope: hubapi.APIScopeAdmin}}
			_, err := newAttachmentServer(counter, objects, f.org, h.Config.Clock).CommandDeleteAttachment(t.Context(), conversations.ScopeInput(scope), f.id, upload.ID)
			if !fired {
				t.Fatal("write callback did not observe the downgrade")
			}
			var apiErr *hubapi.NativeError
			if !errors.As(hubapi.FromFeatureError(err), &apiErr) || apiErr.Status != http.StatusForbidden {
				t.Fatalf("downgraded delete err = %v, want 403", err)
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				attachment, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), f.project, f.id, upload.ID)
				if err != nil {
					return err
				}
				if attachment.DeletedAt != nil || attachment.ContentID == "" {
					return errors.New("downgraded deletion changed attachment ownership")
				}
				used, err := r.CollaborationBytes(t.Context())
				if err != nil {
					return err
				}
				stored, err := r.ArchiveBytes(t.Context())
				if err == nil && (used != collaboration || stored != archive) {
					return errors.New("downgraded deletion changed accounting")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil), http.StatusOK)
			if _, err := admin.ExecContext(t.Context(), `UPDATE api_tokens SET operator_key_scope=$2 WHERE organization_id=$1 AND id=$3`, f.org, originalScope, hubfixture.AdminCredentialID); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNoContent)
		})
	}
	for _, f := range fixtures {
		t.Run(string(f.org)+"_send", func(t *testing.T) {
			upload := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "send.txt", "text/plain", []byte("sent payload"))
			command := conversation.Command{Key: "cmd_attachment_send", Kind: conversation.CommandMessage, Text: "attached", Attachments: []string{upload.ID}}
			response := h.Request(t, http.MethodPost, f.base+"/conversations/"+f.other+"/commands", h.AdminToken(), command)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var receipt conversation.Receipt
			hubfixture.Decode(t, response, &receipt)
			replay := h.Request(t, http.MethodPost, f.base+"/conversations/"+f.other+"/commands", h.AdminToken(), command)
			hubfixture.RequireStatus(t, replay, http.StatusOK)
			var replayReceipt conversation.Receipt
			hubfixture.Decode(t, replay, &replayReceipt)
			if replayReceipt.MessageID != receipt.MessageID {
				t.Fatal("replay changed message")
			}
			page := h.Request(t, http.MethodGet, f.base+"/conversations/"+f.other, h.AdminToken(), nil)
			hubfixture.RequireStatus(t, page, http.StatusOK)
			var body conversations.ConversationSnapshot
			hubfixture.Decode(t, page, &body)
			if len(body.Messages) != 1 || body.Messages[0].ID != receipt.MessageID || len(body.Messages[0].Attachments) != 1 || body.Messages[0].Attachments[0] != upload.Attachment {
				t.Fatalf("read differs: %+v", body.Messages)
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				owner := r.(conversationstore.AttachmentReader)
				items, err := owner.MessageAttachments(t.Context(), f.project, f.other, []string{receipt.MessageID, "msg_absent"})
				if err != nil {
					return err
				}
				if len(items) != 1 || len(items[receipt.MessageID]) != 1 || items[receipt.MessageID][0].ID != upload.ID {
					t.Fatalf("selected attachment batch differs: %+v", items)
				}
				other, err := owner.MessageAttachments(t.Context(), f.project, f.id, []string{receipt.MessageID})
				if err != nil {
					return err
				}
				if len(other) != 0 {
					t.Fatal("batch leaked another conversation")
				}
				for _, size := range []int{0, corestore.MaxPageSize, corestore.MaxPageSize + 1} {
					ids := make([]string, size)
					for i := range ids {
						ids[i] = fmt.Sprintf("msg_absent_%d", i)
					}
					_, err := owner.MessageAttachments(t.Context(), f.project, f.other, ids)
					if size > corestore.MaxPageSize {
						if !errors.Is(err, corestore.ErrInvalidPage) {
							t.Fatalf("attachment batch bound: %v", err)
						}
					} else if err != nil {
						return err
					}
					_, err = owner.MessageSequences(t.Context(), f.other, ids)
					if size > corestore.MaxPageSize {
						if !errors.Is(err, corestore.ErrInvalidPage) {
							t.Fatalf("sequence batch bound: %v", err)
						}
					} else if err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			scope := hubscope.NativeScope{Organization: f.org, Project: f.project, Credential: hubapi.APICredential{ID: hubfixture.AdminCredentialID, Hash: apikey.HashToken(h.AdminToken()), Scope: hubapi.APIScopeAdmin}}
			retainedMessageWant := body.Messages[0]
			retainedMessageWant.Attachments = nil
			retainedMessageWant.Text = "retained accepted snapshot"
			retainedData, err := json.Marshal(retainedMessageWant)
			if err != nil {
				t.Fatal(err)
			}
			envelope, err := json.Marshal(conversations.ConversationContent{Data: retainedData})
			if err != nil {
				t.Fatal(err)
			}
			retainedRef, err := objects.PublishContent(t.Context(), string(f.org), envelope)
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
				contentID := conversations.ContentArchiveID(string(f.org), retainedRef)
				if err := w.PutConversationContent(t.Context(), conversationstore.ContentObject{OrganizationID: f.org, ID: contentID, Reference: retainedRef, CreatedAt: time.Now().UTC()}); err != nil {
					return err
				}
				event, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{OrganizationID: f.org, ConversationID: f.other, ContentReference: contentID, Event: conversation.Event{Type: conversation.EventMessageAccepted, Data: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}})
				body.Cursor = event.Seq
				return err
			}); err != nil {
				t.Fatal(err)
			}
			streamResponse := httptest.NewRecorder()
			stream := conversations.NewConversationStream(echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), streamResponse))
			if _, err := newAttachmentServer(repository, objects, f.org, h.Config.Clock).ReplayPGConversationEvents(t.Context(), conversations.ScopeInput(scope), stream, f.other, 0, body.Cursor); err != nil {
				t.Fatal(err)
			}
			frameReader := bufio.NewReader(bytes.NewReader(streamResponse.Body.Bytes()))
			frame, err := readSSEFrame(frameReader)
			if err != nil {
				t.Fatal(err)
			}
			var accepted conversations.ConversationMessageResource
			if err := json.Unmarshal([]byte(frame.Data), &accepted); err != nil {
				t.Fatal(err)
			}
			if frame.Event != string(conversation.EventMessageAccepted) || accepted.Seq != body.Messages[0].Seq || len(accepted.Attachments) != 1 || accepted.Attachments[0] != upload.Attachment {
				t.Fatalf("event differs: %+v %+v", frame, accepted)
			}
			receiptFrame, err := readSSEFrame(frameReader)
			if err != nil {
				t.Fatal(err)
			}
			if receiptFrame.Event != string(conversation.EventCommandReceipt) || receiptFrame.ID == frame.ID {
				t.Fatalf("receipt order differs: %+v", receiptFrame)
			}
			retainedFrame, err := readSSEFrame(frameReader)
			if err != nil {
				t.Fatal(err)
			}
			var retainedMessage conversations.ConversationMessageResource
			if err := json.Unmarshal([]byte(retainedFrame.Data), &retainedMessage); err != nil {
				t.Fatal(err)
			}
			if retainedFrame.Event != frame.Event || retainedFrame.ID != fmt.Sprint(body.Cursor) || retainedFrame.Data != string(retainedData) || retainedMessage.ID != accepted.ID || retainedMessage.Seq != accepted.Seq {
				t.Fatalf("retained envelope replay differs: %+v %+v", retainedFrame, retainedMessage)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil), http.StatusOK)
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusForbidden)

			var boundMessage, reference, inline string
			if err := admin.QueryRowContext(t.Context(), `SELECT a.message_id,e.content_attachment_id,e.body_json FROM conversation_attachments a JOIN conversation_events e ON e.organization_id=a.organization_id AND e.conversation_id=a.conversation_id AND e.type='message.accepted' WHERE a.organization_id=$1 AND a.id=$2`, f.org, upload.ID).Scan(&boundMessage, &reference, &inline); err != nil {
				t.Fatal(err)
			}
			if boundMessage != receipt.MessageID || reference == "" || inline != "{}" {
				t.Fatalf("binding/event %s %s %s", boundMessage, reference, inline)
			}
			command.Text = "different"
			hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, f.base+"/conversations/"+f.other+"/commands", h.AdminToken(), command), http.StatusConflict)
			command.Text = "attached"
			command.Key = "cmd_second_claim"
			hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, f.base+"/conversations/"+f.other+"/commands", h.AdminToken(), command), http.StatusUnprocessableEntity)

			candidate := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "claim.txt", "text/plain", []byte("claim payload"))
			claimURL := f.base + "/conversations/" + f.other + "/commands"
			for _, tc := range []struct{ name, column, value string }{
				{"foreign_principal", "principal_id", "another_principal"},
				{"expired", "expires_at", "2000-01-01T00:00:00Z"},
				{"invalid_size", "size", "20971521"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var original string
					if err := admin.QueryRowContext(t.Context(), `SELECT `+tc.column+`::text FROM conversation_attachments WHERE organization_id=$1 AND id=$2`, f.org, candidate.ID).Scan(&original); err != nil {
						t.Fatal(err)
					}
					if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET `+tc.column+`=$3 WHERE organization_id=$1 AND id=$2`, f.org, candidate.ID, tc.value); err != nil {
						t.Fatal(err)
					}
					defer func() {
						if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET `+tc.column+`=$3 WHERE organization_id=$1 AND id=$2`, f.org, candidate.ID, original); err != nil {
							t.Error(err)
						}
					}()
					response := h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: "cmd_" + tc.name, Kind: conversation.CommandMessage, Text: "candidate", Attachments: []string{candidate.ID}})
					hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
				})
			}
			other := fixtures[0]
			if other.org == f.org {
				other = fixtures[1]
			}
			for _, target := range []string{f.base + "/conversations/" + f.id + "/commands", other.base + "/conversations/" + other.other + "/commands"} {
				hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, target, h.AdminToken(), conversation.Command{Key: "cmd_foreign", Kind: conversation.CommandMessage, Text: "foreign", Attachments: []string{candidate.ID}}), http.StatusUnprocessableEntity)
			}

			for _, ids := range [][]string{{candidate.ID, candidate.ID}, {candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID, candidate.ID}} {
				hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: "cmd_invalid_selection", Kind: conversation.CommandMessage, Attachments: ids}), http.StatusUnprocessableEntity)
			}
			objects.onIO = func() error {
				_, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET name='changed.txt' WHERE organization_id=$1 AND id=$2`, f.org, candidate.ID)
				return err
			}
			changed := h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: "cmd_changed", Kind: conversation.CommandMessage, Text: "source", Attachments: []string{candidate.ID}})
			objects.onIO = nil
			if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET name='claim.txt' WHERE organization_id=$1 AND id=$2`, f.org, candidate.ID); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, changed, http.StatusConflict)

			large := bytes.Repeat([]byte("x"), conversation.MaxAttachmentBytes/2+1)
			largeIDs := []string{}
			for i := range 2 {
				a := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, fmt.Sprintf("large%d.txt", i), "text/plain", large)
				largeIDs = append(largeIDs, a.ID)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: "cmd_total", Kind: conversation.CommandMessage, Attachments: largeIDs}), http.StatusUnprocessableEntity)
			for _, id := range largeIDs {
				hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, conversations.ConversationAttachmentURL(f.org, f.project, f.other, id), h.AdminToken(), nil), http.StatusNoContent)
			}
			start := make(chan struct{})
			results := make(chan *httptest.ResponseRecorder, 2)
			var workers sync.WaitGroup
			for i := range 2 {
				workers.Go(func() {
					<-start
					results <- h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: fmt.Sprintf("cmd_race_%d", i), Kind: conversation.CommandMessage, Text: "race", Attachments: []string{candidate.ID}})
				})
			}
			close(start)
			workers.Wait()
			close(results)
			winners := 0
			for result := range results {
				if result.Code == http.StatusOK {
					winners++
				} else if result.Code != http.StatusUnprocessableEntity && result.Code != http.StatusConflict {
					t.Fatalf("race status %d: %s", result.Code, result.Body.String())
				}
			}
			if winners != 1 {
				t.Fatalf("claim winners=%d", winners)
			}
			page = h.Request(t, http.MethodGet, f.base+"/conversations/"+f.other, h.AdminToken(), nil)
			hubfixture.RequireStatus(t, page, http.StatusOK)
			hubfixture.Decode(t, page, &body)
			bound := 0
			for _, message := range body.Messages {
				for _, a := range message.Attachments {
					if a.ID == candidate.ID {
						bound++
					}
				}
			}
			if bound != 1 || len(body.Messages) != 2 {
				t.Fatalf("race double-bound or leaked message: %+v", body.Messages)
			}
			revokedUpload := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.other, "revoke.txt", "text/plain", []byte("revoke send"))
			objects.onIO = func() error {
				_, err := admin.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at=$2 WHERE id=$3 AND organization_id=$1`, f.org, time.Now().UTC(), hubfixture.AdminCredentialID)
				return err
			}
			revoked := h.Request(t, http.MethodPost, claimURL, h.AdminToken(), conversation.Command{Key: "cmd_revoked_send", Kind: conversation.CommandMessage, Text: "revoked", Attachments: []string{revokedUpload.ID}})
			objects.onIO = nil
			if _, err := admin.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at=NULL WHERE id=$2 AND organization_id=$1`, f.org, hubfixture.AdminCredentialID); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, revoked, http.StatusForbidden)
		})
	}
	baseUsage := map[tracker.OrganizationID]int64{}
	for _, f := range fixtures {
		if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			baseUsage[f.org], err = r.CollaborationBytes(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	usage := func(f fixture, want int64) {
		t.Helper()
		if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
			got, err := r.CollaborationBytes(t.Context())
			if err == nil && got != want+baseUsage[f.org] {
				return fmt.Errorf("usage=%d want=%d", got, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range fixtures {
		t.Run(string(f.org), func(t *testing.T) {
			payload := []byte("example attachment")
			response := postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload, "upload")
			hubfixture.RequireStatus(t, response, http.StatusCreated)
			var upload conversation.AttachmentUpload
			hubfixture.Decode(t, response, &upload)
			usage(f, int64(len(payload)))
			var archive int64
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				archive, err = r.ArchiveBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			before := objects.publications
			replay := postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload, "upload")
			hubfixture.RequireStatus(t, replay, http.StatusCreated)
			if !bytes.Equal(response.Body.Bytes(), replay.Body.Bytes()) || objects.publications != before {
				t.Fatal("replay changed receipt or published content")
			}
			hubfixture.RequireStatus(t, postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", []byte("different"), "upload"), http.StatusConflict)
			read := h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil)
			hubfixture.RequireStatus(t, read, http.StatusOK)
			if !bytes.Equal(read.Body.Bytes(), payload) {
				t.Fatal("download differs")
			}
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				hubfixture.RequireStatus(t, h.Request(t, method, f.base+"/conversations/"+f.other+"/attachments/"+upload.ID, h.AdminToken(), nil), http.StatusNotFound)
				other := fixtures[1]
				if other.org == f.org {
					other = fixtures[0]
				}
				hubfixture.RequireStatus(t, h.Request(t, method, other.base+"/conversations/"+other.id+"/attachments/"+upload.ID, h.AdminToken(), nil), http.StatusNotFound)
			}
			objects.onIO = func() error {
				_, err := admin.ExecContext(t.Context(), `UPDATE projects SET deleted_at=$3 WHERE organization_id=$1 AND id=$2`, f.org, f.project, time.Now().UTC())
				return err
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil), http.StatusNotFound)
			objects.onIO = nil
			if _, err := admin.ExecContext(t.Context(), `UPDATE projects SET deleted_at=NULL WHERE organization_id=$1 AND id=$2`, f.org, f.project); err != nil {
				t.Fatal(err)
			}
			objects.setFail(true)
			failed := postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "failure.txt", "text/plain", []byte("unpublished"), "failure")
			hubfixture.RequireStatus(t, failed, http.StatusInternalServerError)
			objects.setFail(false)
			previous, staged := archive, 0
			if err := admin.QueryRowContext(t.Context(), `SELECT (SELECT compressed_bytes FROM archive_usage_counters WHERE organization_id=$1),(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='conversation-upload')`, f.org).Scan(&archive, &staged); err != nil || staged != 1 || archive <= previous {
				t.Fatalf("uncertain upload keeps exactly its staged reservation: staged=%d archive=%d before=%d err=%v", staged, archive, previous, err)
			}
			usage(f, int64(len(payload)))
			duplicate := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.id, "duplicate.txt", "text/plain", payload)
			usage(f, 2*int64(len(payload)))
			objects.onIO = func() error { return fmt.Errorf("blob unavailable") }
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, duplicate.URL, h.AdminToken(), nil), http.StatusInternalServerError)
			objects.onIO = nil
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, duplicate.URL, h.AdminToken(), nil), http.StatusNoContent)
			usage(f, int64(len(payload)))
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil), http.StatusOK)
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				n, err := r.ArchiveBytes(t.Context())
				if err == nil && n <= 0 {
					return fmt.Errorf("shared archive lost ownership")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNoContent)
			usage(f, int64(len(payload)))
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				n, err := r.ArchiveBytes(t.Context())
				if err == nil && n != archive {
					return fmt.Errorf("deleted archive bytes=%d", n)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil), http.StatusNotFound)
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNotFound)
			hubfixture.RequireStatus(t, postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload, "upload"), http.StatusConflict)
			baseUsage[f.org] += int64(len(payload))
		})
	}
	for _, f := range fixtures {
		t.Run(string(f.org)+"_revocation", func(t *testing.T) {
			payload := []byte("revocation attachment")
			upload := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload)
			fired := false
			objects.onIO = func() error {
				if fired {
					return nil
				}
				fired = true
				return repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RevokeAccessCredential(t.Context(), hubfixture.AdminCredentialID, time.Now().UTC())
				})
			}
			response := h.Request(t, http.MethodGet, upload.URL, h.AdminToken(), nil)
			objects.onIO = nil
			hubfixture.RequireStatus(t, response, http.StatusForbidden)
			if bytes.Contains(response.Body.Bytes(), payload) {
				t.Fatal("revoked read disclosed payload")
			}
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				hubfixture.RequireStatus(t, h.Request(t, method, upload.URL, h.AdminToken(), nil), http.StatusUnauthorized)
			}
			hubfixture.RequireStatus(t, postConversationAttachment(t, h.Handler(), f.base, h.AdminToken(), f.id, "example.txt", "text/plain", payload, "revoked"), http.StatusUnauthorized)
			usage(f, int64(len(payload)))
			if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.org, ID: "credential_current", Name: "Example", Hash: apikey.HashToken("example-current-token"), Scope: "admin", KeyScope: "admin", Kind: "service", ProjectAccess: "all", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()})
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(t.Context(), `UPDATE conversations SET owner_principal_id='credential_current' WHERE organization_id=$1`, f.org); err != nil {
				t.Fatal(err)
			}
			fired = false
			objects.onIO = func() error {
				if fired {
					return nil
				}
				fired = true
				return repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RevokeAccessCredential(t.Context(), "credential_current", time.Now().UTC())
				})
			}
			response = postConversationAttachment(t, h.Handler(), f.base, "example-current-token", f.id, "example.txt", "text/plain", []byte("must not commit"), "in-flight")
			objects.onIO = nil
			hubfixture.RequireStatus(t, response, http.StatusForbidden)
			usage(f, int64(len(payload)))
		})
	}
}

type attachmentWriteProbe struct {
	tenantstore.Repository
	beforeWrite func() error
}

func (r *attachmentWriteProbe) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	if r.beforeWrite != nil {
		before := r.beforeWrite
		r.beforeWrite = nil
		if err := before(); err != nil {
			return err
		}
	}
	return r.Repository.WriteTenant(ctx, org, workload, write)
}

func (r *attachmentWriteProbe) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, org, workload, read)
}

func TestConversationAttachmentPostgresSweep(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	objects := &conversationContentFixture{}
	h := hubfixture.Open(t, hubfixture.Config{
		Clock:        func() time.Time { return now },
		Conversation: &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: objects},
	})
	repository, admin := h.Repository, h.Admin
	type fixture struct {
		org             tracker.OrganizationID
		project         tracker.ProjectID
		id, other, base string
	}
	fixtures := []fixture{}
	for i := range 2 {
		org := tracker.OrganizationID(fmt.Sprintf("org_attachment_%d", i))
		hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: org, Name: "Example", Slug: fmt.Sprintf("example-%d", i)})
		hubfixture.SeedAdmin(t, repository, org, h.AdminToken(), now)
		f := fixture{org: org, project: tracker.ProjectID(fmt.Sprintf("project_attachment_%d", i)), id: conversation.NewConversationID(), other: conversation.NewConversationID()}
		f.base = fmt.Sprintf("/api/v2/organizations/%s/projects/%s", f.org, f.project)
		if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.org, ID: f.project, Name: "Example", Slug: "example", Profile: "native", CreatedAt: now}, States: hubfixture.States()}); err != nil {
				return err
			}
			for _, id := range []string{f.id, f.other} {
				if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: f.org, ProjectID: f.project, ID: id, OwnerPrincipalID: hubfixture.AdminCredentialID, Origin: conversations.ConversationOriginUser, Title: "Example", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, Revision: 1, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now}, Preferences: conversation.DefaultPreferences(), CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT(organization_id,name) DO UPDATE SET value=0`, f.org); err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, f)
	}

	type candidate struct {
		fixture fixture
		upload  conversation.AttachmentUpload
		expired bool
		deleted bool
	}
	var candidates []candidate
	before := map[tracker.OrganizationID]int64{}
	for _, f := range fixtures {
		for _, state := range []string{"expired", "boundary", "live", "deleted", "sent"} {
			attachmentFixture := f
			if state == "expired" {
				attachmentFixture.id = f.other
			}
			upload := uploadConversationAttachmentHTTP(t, h.Handler(), f.base, h.AdminToken(), attachmentFixture.id, state+".txt", "text/plain", []byte(state))
			candidates = append(candidates, candidate{attachmentFixture, upload, state == "expired" || state == "boundary", state == "deleted"})
			switch state {
			case "expired", "boundary":
				expires := now
				if state == "expired" {
					expires = now.Add(-time.Second)
				}
				if _, err := admin.ExecContext(t.Context(), `UPDATE conversation_attachments SET expires_at=$3 WHERE organization_id=$1 AND id=$2`, f.org, upload.ID, expires); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, upload.URL, h.AdminToken(), nil), http.StatusNoContent)
			case "sent":
				command := conversation.Command{Key: "cmd_sweep_sent", Kind: conversation.CommandMessage, Text: "sent", Attachments: []string{upload.ID}}
				hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, f.base+"/conversations/"+f.id+"/commands", h.AdminToken(), command), http.StatusOK)
			}
		}
		if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.(conversationstore.RemovalWriter).DeleteConversation(t.Context(), f.project, f.other, now)
		}); err != nil {
			t.Fatal(err)
		}
		if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			before[f.org], err = r.CollaborationBytes(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range fixtures {
		t.Run(string(f.org), func(t *testing.T) {
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Background, func(r tenantstore.Reader) error {
				owner := r.(conversationstore.AttachmentReader)
				if _, err := owner.AttachmentConversation(t.Context(), f.project, f.other); !errors.Is(err, corestore.ErrNotFound) {
					return fmt.Errorf("removed attachment parent remains readable: %v", err)
				}
				items, err := owner.ExpiredConversationAttachments(t.Context(), now, 1)
				if err == nil && (len(items) != 1 || items[0].Name != "expired.txt") {
					return fmt.Errorf("expiry ordering or bound differs: %+v", items)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var archiveBytes int64
			if err := admin.QueryRowContext(t.Context(), `SELECT compressed_bytes FROM archive_usage_counters WHERE organization_id=$1`, f.org).Scan(&archiveBytes); err != nil {
				t.Fatal(err)
			}
			writeErr := errors.New("attachment write unavailable")
			swept, err := newConversationSweeper(&attachmentWriteProbe{Repository: repository, beforeWrite: func() error { return writeErr }}, f.org, h.Config.Clock).SweepAttachments(t.Context())
			if !errors.Is(err, writeErr) || swept != 0 {
				t.Fatalf("failed sweep=%d err=%v", swept, err)
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				used, err := r.CollaborationBytes(t.Context())
				if err == nil && used != before[f.org] {
					return fmt.Errorf("failed cleanup refunded quota: %d", used)
				}
				items, readErr := r.(conversationstore.AttachmentReader).ExpiredConversationAttachments(t.Context(), now, 2)
				if readErr == nil && len(items) != 2 {
					return errors.New("failed cleanup removed attachment")
				}
				return errors.Join(err, readErr)
			}); err != nil {
				t.Fatal(err)
			}
			var concurrentSweeper *conversations.ConversationService
			counter := &attachmentWriteProbe{Repository: repository, beforeWrite: func() error {
				swept, err := concurrentSweeper.SweepAttachments(t.Context())
				if err == nil && swept != 2 {
					return fmt.Errorf("concurrent sweep=%d want=2", swept)
				}
				return err
			}}
			concurrentSweeper = newConversationSweeper(repository, f.org, h.Config.Clock)
			probedSweeper := newConversationSweeper(counter, f.org, h.Config.Clock)
			for _, want := range []int{0, 0} {
				if swept, err := probedSweeper.SweepAttachments(t.Context()); err != nil || swept != want {
					t.Fatalf("sweep = %d, %v; want %d", swept, err, want)
				}
			}
			for _, other := range fixtures {
				if err := repository.ReadTenant(t.Context(), other.org, corestore.Serving, func(r tenantstore.Reader) error {
					used, err := r.CollaborationBytes(t.Context())
					want := before[other.org]
					if err == nil && used != want {
						return fmt.Errorf("organization %s usage=%d want=%d", other.org, used, want)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				stored, err := r.ArchiveBytes(t.Context())
				if err == nil && stored != archiveBytes {
					return fmt.Errorf("expiry refunded retained archive bytes: got %d, want %d", stored, archiveBytes)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for _, a := range candidates {
				if a.fixture.org != f.org {
					continue
				}
				if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
					stored, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), f.project, a.fixture.id, a.upload.ID)
					if err == nil && ((stored.DeletedAt != nil) != (a.expired || a.deleted) || stored.ContentID == "") {
						return fmt.Errorf("incorrect attachment retention: %s", a.upload.Name)
					}
					var owners int
					if err == nil {
						err = admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='conversation-attachment' AND owner_id=$2`, f.org, a.upload.ID).Scan(&owners)
					}
					if err == nil && owners != 1 {
						return fmt.Errorf("incorrect archive ownership: %s", a.upload.ID)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				want := http.StatusOK
				if a.expired || a.deleted {
					want = http.StatusNotFound
				}
				hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, a.upload.URL, h.AdminToken(), nil), want)
			}
		})
	}
}

func TestConversationAttachmentPostgresReclaim(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	objects := &conversationContentFixture{}
	h := hubfixture.Open(t, hubfixture.Config{
		Clock:        clock,
		Conversation: &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: objects},
	})
	repository, admin := h.Repository, h.Admin
	type fixture struct {
		org             tracker.OrganizationID
		project         tracker.ProjectID
		id, other, base string
		itemID          tracker.NativeWorkItemID
	}
	var fixtures []fixture
	for i := range 2 {
		org := tracker.OrganizationID(fmt.Sprintf("org_reclaim_%d", i))
		hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: org, Name: "Example", Slug: fmt.Sprintf("reclaim-%d", i)})
		hubfixture.SeedAdmin(t, repository, org, h.AdminToken(), now)
		f := fixture{org: org, project: tracker.ProjectID(fmt.Sprintf("project_reclaim_%d", i)), id: conversation.NewConversationID(), other: conversation.NewConversationID(), itemID: tracker.NativeWorkItemID(fmt.Sprintf("wi_reclaim_%d", i))}
		f.base = fmt.Sprintf("/api/v2/organizations/%s/projects/%s", f.org, f.project)
		if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.org, ID: f.project, Name: "Example", Slug: "example", Profile: "native", CreatedAt: now}, States: hubfixture.States()}); err != nil {
				return err
			}
			for _, id := range []string{f.id, f.other} {
				if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: f.org, ProjectID: f.project, ID: id, OwnerPrincipalID: hubfixture.AdminCredentialID, Origin: conversations.ConversationOriginUser, Title: "Example", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, Revision: 1, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now}, Preferences: conversation.DefaultPreferences(), CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: f.org, ProjectID: f.project, NativeID: f.itemID, Number: 1, Title: "Example", ActorKind: new("human"), ActorPrincipalID: new(hubfixture.AdminCredentialID), WorkflowStateName: new("Todo"), CreatedAt: now}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT(organization_id,name) DO UPDATE SET value=0`, f.org); err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, f)
	}

	readContentObject := func(t *testing.T, f fixture, convID, attID string) conversationstore.ContentObject {
		t.Helper()
		var object conversationstore.ContentObject
		if err := repository.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
			a, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), f.project, convID, attID)
			if err != nil {
				return err
			}
			object, err = r.ConversationContent(t.Context(), a.ContentID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return object
	}
	readCharges := func(t *testing.T, org tracker.OrganizationID) (int64, int64) {
		t.Helper()
		var collaboration, archive int64
		if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			collaboration, err = r.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			archive, err = r.ArchiveBytes(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return collaboration, archive
	}
	countRefs := func(t *testing.T, org tracker.OrganizationID, contentID, archiveID string) (int, int, int, int) {
		t.Helper()
		var attachments, owners, contents, archives int
		if err := admin.QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2),
			(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$3),
			(SELECT count(*) FROM conversation_content_objects WHERE organization_id=$1 AND id=$2),
			(SELECT count(*) FROM archive_objects WHERE organization_id=$1 AND id=$3)`,
			org, contentID, archiveID).Scan(&attachments, &owners, &contents, &archives); err != nil {
			t.Fatal(err)
		}
		return attachments, owners, contents, archives
	}

	// Upload identical shared payload in both tenants to prove tenant isolation.
	sharedPayload := []byte("shared reclaim payload")
	sharedSize := int64(len(sharedPayload))
	first0 := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].id, "shared1.txt", "text/plain", sharedPayload)
	second0 := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "shared2.txt", "text/plain", sharedPayload)
	tenant1Copy := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "tenant1.txt", "text/plain", sharedPayload)
	obj0 := readContentObject(t, fixtures[0], fixtures[0].id, first0.ID)
	obj1 := readContentObject(t, fixtures[1], fixtures[1].id, tenant1Copy.ID)

	sweeper0 := newConversationSweeperWithContents(repository, fixtures[0].org, h.Config.Clock, objects)
	sweeper1 := newConversationSweeperWithContents(repository, fixtures[1].org, h.Config.Clock, objects)

	// Deleting the first of two shared references refunds one copy and preserves the blob.
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, first0.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep while shared = %d, %v; want 0", swept, err)
	}
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[0].org), obj0.Reference); err != nil || !bytes.Equal(stored, sharedPayload) {
		t.Fatalf("shared blob missing before final deletion: %q, %v", stored, err)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != sharedSize || arch != obj0.Reference.CompressedSize {
		t.Fatalf("shared charges = (%d, %d); want (%d, %d)", collab, arch, sharedSize, obj0.Reference.CompressedSize)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[0].org, obj0.ID, obj0.ArchiveID); att != 1 || own != 1 || cnt != 1 || arc != 1 {
		t.Fatalf("shared refs = (%d,%d,%d,%d); want (1,1,1,1)", att, own, cnt, arc)
	}

	// Deleting the final reference retains blob and charge until maintenance runs.
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, second0.URL, h.AdminToken(), nil), http.StatusNoContent)
	if collab, arch := readCharges(t, fixtures[0].org); collab != sharedSize || arch != obj0.Reference.CompressedSize {
		t.Fatalf("pre-reclaim charges = (%d, %d); want (%d, %d)", collab, arch, sharedSize, obj0.Reference.CompressedSize)
	}
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("final reclaim sweep = %d, %v; want 1", swept, err)
	}
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed reclaim sweep = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[0].org), obj0.Reference); err == nil {
		t.Fatal("reclaimed org 0 blob remained readable")
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != 0 || arch != 0 {
		t.Fatalf("post-reclaim org 0 charges = (%d, %d); want (0, 0)", collab, arch)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[0].org, obj0.ID, obj0.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("post-reclaim org 0 refs = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	// Org 1's identical payload is completely unaffected.
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[1].org), obj1.Reference); err != nil || !bytes.Equal(stored, sharedPayload) {
		t.Fatalf("org 1 blob affected by org 0 reclaim: %q, %v", stored, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != sharedSize || arch != obj1.Reference.CompressedSize {
		t.Fatalf("org 1 charges = (%d, %d); want (%d, %d)", collab, arch, sharedSize, obj1.Reference.CompressedSize)
	}

	// Blob referenced by a comment (native_comments.body_object_key) survives until the comment is removed.
	commentPayload := []byte("comment referenced payload")
	commentUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].id, "comment.txt", "text/plain", commentPayload)
	commentObj := readContentObject(t, fixtures[0], fixtures[0].id, commentUpload.ID)
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_comments(organization_id,id,project_id,work_item_id,sequence,body_object_key,actor_kind,actor_principal_id) VALUES($1,'cmt_ref_1',$2,$3,1,$4,'human',$5)`, fixtures[0].org, fixtures[0].project, fixtures[0].itemID, commentObj.Reference.Key, hubfixture.AdminCredentialID); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, commentUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep with comment reference = %d, %v; want 0", swept, err)
	}
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[0].org), commentObj.Reference); err != nil || !bytes.Equal(stored, commentPayload) {
		t.Fatalf("comment-referenced blob deleted: %q, %v", stored, err)
	}
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM native_comments WHERE organization_id=$1 AND id='cmt_ref_1'`, fixtures[0].org); err != nil {
		t.Fatal(err)
	}
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after comment removal = %d, %v; want 1", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[0].org), commentObj.Reference); err == nil {
		t.Fatal("comment blob remained after comment removal")
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != 0 || arch != 0 {
		t.Fatalf("post-comment-reclaim charges = (%d, %d); want (0, 0)", collab, arch)
	}

	// Blob referenced by an ownerless-but-live conversation_messages row survives until removed.
	messagePayload := []byte("ownerless message payload")
	messageUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].id, "msg.txt", "text/plain", messagePayload)
	messageObj := readContentObject(t, fixtures[0], fixtures[0].id, messageUpload.ID)
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO conversation_messages(organization_id,conversation_id,id,seq,role,kind,delivery,actor_kind,actor_principal_id,content_attachment_id,created_at,updated_at) VALUES($1,$2,'msg_ownerless_1',99,'user','text','saved','human',$3,$4,$5,$5)`, fixtures[0].org, fixtures[0].id, hubfixture.AdminCredentialID, messageObj.ID, now); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, messageUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep with ownerless message reference = %d, %v; want 0", swept, err)
	}
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[0].org), messageObj.Reference); err != nil || !bytes.Equal(stored, messagePayload) {
		t.Fatalf("ownerless-referenced blob deleted: %q, %v", stored, err)
	}
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM conversation_messages WHERE organization_id=$1 AND id='msg_ownerless_1'`, fixtures[0].org); err != nil {
		t.Fatal(err)
	}
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after ownerless reference removal = %d, %v; want 1", swept, err)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != 0 || arch != 0 {
		t.Fatalf("post-ownerless-reclaim charges = (%d, %d); want (0, 0)", collab, arch)
	}

	// Retry after finalize write failure preserves idempotent refund.
	retryPayload := []byte("retry finalize payload")
	retryUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].other, "retry.txt", "text/plain", retryPayload)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, retryUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	finalizeErr := errors.New("finalize write unavailable")
	probeRepo := &countedWriteProbe{Repository: repository, onWrite: func(n int) error {
		if n == 2 {
			return finalizeErr
		}
		return nil
	}}
	if swept, err := newConversationSweeperWithContents(probeRepo, fixtures[1].org, h.Config.Clock, objects).SweepAttachments(t.Context()); !errors.Is(err, finalizeErr) || swept != 0 {
		t.Fatalf("finalize failure sweep = %d, %v; want 0 and finalizeErr", swept, err)
	}
	if collab, _ := readCharges(t, fixtures[1].org); collab != sharedSize+int64(len(retryPayload)) {
		t.Fatalf("charge after failed finalize = %d; want %d", collab, sharedSize+int64(len(retryPayload)))
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("retry sweep = %d, %v; want 1", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("second retry sweep = %d, %v; want 0", swept, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != sharedSize || arch != obj1.Reference.CompressedSize {
		t.Fatalf("org 1 charges after retry = (%d, %d); want (%d, %d)", collab, arch, sharedSize, obj1.Reference.CompressedSize)
	}

	// Concurrent identical-bytes upload during reclaim is fenced so reclaim cannot delete a newly committed blob.
	racePayload := []byte("concurrent upload during reclaim")
	raceUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].id, "race.txt", "text/plain", racePayload)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, raceUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	var concurrentStatus int
	objects.mu.Lock()
	objects.onDelete = func(_ string) error {
		resp := postConversationAttachment(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "race-again.txt", "text/plain", racePayload, hubapi.NewID("idem"))
		concurrentStatus = resp.Code
		return nil
	}
	objects.mu.Unlock()
	sweptRace, err := sweeper0.SweepAttachments(t.Context())
	objects.mu.Lock()
	objects.onDelete = nil
	objects.mu.Unlock()
	if err != nil || sweptRace != 1 {
		t.Fatalf("race reclaim sweep = %d, %v; want 1", sweptRace, err)
	}
	if concurrentStatus != http.StatusConflict {
		t.Fatalf("concurrent upload during reclaim status = %d; want 409", concurrentStatus)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != 0 || arch != 0 {
		t.Fatalf("post-race-reclaim charges = (%d, %d); want (0, 0)", collab, arch)
	}
	reuploaded := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "race-retry.txt", "text/plain", racePayload)
	download := h.Request(t, http.MethodGet, reuploaded.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, download, http.StatusOK)
	if !bytes.Equal(download.Body.Bytes(), racePayload) {
		t.Fatalf("reuploaded attachment body = %q; want %q", download.Body.Bytes(), racePayload)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, reuploaded.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("cleanup reuploaded sweep = %d, %v; want 1", swept, err)
	}

	// Overlapping sweepers: a stale delete paused after planning cannot remove a replacement attachment uploaded after another sweeper finishes.
	overlapPayload := []byte("overlapping sweeper replacement payload")
	overlapUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "overlap.txt", "text/plain", overlapPayload)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, overlapUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	planCommitted := make(chan struct{})
	releaseStale := make(chan struct{})
	staleRepo := &afterWriteProbe{Repository: repository, afterWrite: func(n int) {
		if n == 1 {
			close(planCommitted)
			<-releaseStale
		}
	}}
	staleSweeper := newConversationSweeperWithContents(staleRepo, fixtures[0].org, h.Config.Clock, objects)
	freshSweeper := newConversationSweeperWithContents(repository, fixtures[0].org, h.Config.Clock, objects)
	type sweepResult struct {
		swept int
		err   error
	}
	staleDone := make(chan sweepResult, 1)
	go func() {
		s, err := staleSweeper.SweepAttachments(t.Context())
		staleDone <- sweepResult{swept: s, err: err}
	}()
	t.Cleanup(func() {
		select {
		case <-releaseStale:
		default:
			close(releaseStale)
		}
	})
	<-planCommitted
	// While the first sweeper holds an unexpired reclaim lease, an overlapping sweeper skips it.
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("overlapping sweeper during active lease = %d, %v; want 0", swept, err)
	}
	// Advance past the reclaim lease so the second sweeper takes over, deletes, and finalizes.
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("takeover sweeper after lease expiry = %d, %v; want 1", swept, err)
	}
	replacement := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "replacement.txt", "text/plain", overlapPayload)
	close(releaseStale)
	staleRes := <-staleDone
	if staleRes.err != nil || staleRes.swept != 0 {
		t.Fatalf("stale sweeper result = %d, %v; want 0, nil", staleRes.swept, staleRes.err)
	}
	replacementResp := h.Request(t, http.MethodGet, replacement.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, replacementResp, http.StatusOK)
	if !bytes.Equal(replacementResp.Body.Bytes(), overlapPayload) {
		t.Fatalf("replacement download = %q; want %q", replacementResp.Body.Bytes(), overlapPayload)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, replacement.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("cleanup replacement sweep = %d, %v; want 1", swept, err)
	}

	// Overlapping sweepers paused inside DeleteContent before the physical delete: takeover and identical re-upload survive when the delayed delete resumes.
	inFlightPayload := []byte("overlapping sweeper in-flight delete payload")
	inFlightUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "inflight.txt", "text/plain", inFlightPayload)
	inFlightObj := readContentObject(t, fixtures[0], fixtures[0].other, inFlightUpload.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, inFlightUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	deletePaused := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var pauseOnce sync.Once
	objects.setOnDelete(func(key string) error {
		if key == inFlightObj.Reference.Key {
			paused := false
			pauseOnce.Do(func() {
				paused = true
				close(deletePaused)
			})
			if paused {
				<-releaseInFlight
			}
		}
		return nil
	})
	t.Cleanup(func() {
		objects.setOnDelete(nil)
		select {
		case <-releaseInFlight:
		default:
			close(releaseInFlight)
		}
	})
	inFlightDone := make(chan sweepResult, 1)
	go func() {
		s, err := sweeper0.SweepAttachments(t.Context())
		inFlightDone <- sweepResult{swept: s, err: err}
	}()
	<-deletePaused
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("overlapping sweeper while delete in flight = %d, %v; want 0", swept, err)
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("takeover sweeper while first delete paused = %d, %v; want 1", swept, err)
	}
	inFlightReplacement := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "inflight-replacement.txt", "text/plain", inFlightPayload)
	close(releaseInFlight)
	inFlightRes := <-inFlightDone
	objects.setOnDelete(nil)
	if inFlightRes.err != nil || inFlightRes.swept != 0 {
		t.Fatalf("resumed stale in-flight sweeper result = %d, %v; want 0, nil", inFlightRes.swept, inFlightRes.err)
	}
	inFlightResp := h.Request(t, http.MethodGet, inFlightReplacement.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, inFlightResp, http.StatusOK)
	if !bytes.Equal(inFlightResp.Body.Bytes(), inFlightPayload) {
		t.Fatalf("in-flight replacement download = %q; want %q", inFlightResp.Body.Bytes(), inFlightPayload)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, inFlightReplacement.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := freshSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("cleanup in-flight replacement sweep = %d, %v; want 1", swept, err)
	}

	// Non-reclaimable deleted rows exceeding one batch (200) do not starve newer reclaimable rows.
	if _, err := admin.ExecContext(t.Context(), `
		WITH rows AS (
			SELECT g,
				'arc_pinned_'||lpad(g::text,4,'0') AS arc_id,
				'att_pinned_'||lpad(g::text,4,'0') AS att_id,
				lpad(to_hex(g),64,'0') AS sha,
				'orgs/'||$1||'/blobs/sha256/00/'||lpad(to_hex(g),64,'0') AS obj_key
			FROM generate_series(1, 200) AS g
		),
		ins_arc AS (
			INSERT INTO archive_objects(organization_id,id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at)
			SELECT $1,arc_id,obj_key,sha,16,16,$8,$9,$10,$11,'',false,$5 FROM rows
		),
		ins_own AS (
			INSERT INTO archive_object_owners(organization_id,archive_id,owner_kind,owner_id,created_at)
			SELECT $1,arc_id,'conversation-attachment',att_id,$5 FROM rows
		),
		ins_cnt AS (
			INSERT INTO conversation_content_objects(organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at)
			SELECT $1,arc_id,arc_id,obj_key,sha,16,16,$8,$9,$10,$11,'',false,$5 FROM rows
		),
		ins_cmt AS (
			INSERT INTO native_comments(organization_id,id,project_id,work_item_id,sequence,body_object_key,actor_kind,actor_principal_id)
			SELECT $1,'cmt_pin_'||lpad(g::text,4,'0'),$2,$4,100+g,obj_key,'human',$6 FROM rows
		)
		INSERT INTO conversation_attachments(organization_id,project_id,conversation_id,id,principal_id,name,mime,size,artifact_ref,content_attachment_id,created_at,expires_at,deleted_at,collaboration_bytes)
		SELECT $1,$2,$3,att_id,$6,'pinned.txt','text/plain',16,'ref_pinned_'||g::text,arc_id,$5,$7,$7::timestamptz + (g * interval '1 microsecond'),0 FROM rows`,
		fixtures[0].org, fixtures[0].project, fixtures[0].id, fixtures[0].itemID, now.Add(-2*time.Hour), hubfixture.AdminCredentialID, now.Add(-time.Hour), obj0.Reference.Codec, obj0.Reference.SchemaVersion, obj0.Reference.Kind, obj0.Reference.Retention); err != nil {
		t.Fatal(err)
	}
	newerPayload := []byte("reclaimable behind 200 pinned rows")
	newerUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[0].base, h.AdminToken(), fixtures[0].other, "newer.txt", "text/plain", newerPayload)
	newerObj := readContentObject(t, fixtures[0], fixtures[0].other, newerUpload.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, newerUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("first batch sweep over pinned rows = %d, %v; want 0", swept, err)
	}
	if swept, err := sweeper0.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("second batch sweep past pinned rows = %d, %v; want 1", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[0].org), newerObj.Reference); err == nil {
		t.Fatal("newer reclaimable blob remained after cursor advance")
	}
	if collab, _ := readCharges(t, fixtures[0].org); collab != 0 {
		t.Fatalf("charge after cursor advance reclaim = %d; want 0", collab)
	}

	// Message prepared with bytes matching a deleted legacy plain-key attachment survives an intervening attachment sweep and remains readable after commit.
	seedLegacyPlainKeyAttachment := func(t *testing.T, f fixture, convID, name, mime string, payload []byte) (conversation.AttachmentUpload, conversationstore.ContentObject) {
		t.Helper()
		ref, err := objects.PublishContent(t.Context(), string(f.org), payload)
		if err != nil {
			t.Fatal(err)
		}
		at := clock().UTC().Truncate(time.Microsecond)
		expires := at.Add(conversation.AttachmentTTL)
		attID := conversation.NewAttachmentID()
		contentID := conversations.ContentArchiveID(string(f.org), ref)
		obj := conversationstore.ContentObject{OrganizationID: f.org, ID: contentID, ArchiveID: contentID, Reference: ref, CreatedAt: at}
		if err := repository.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.LockArchiveAccounting(t.Context()); err != nil {
				return err
			}
			if _, err := w.AdjustCollaborationBytes(t.Context(), int64(len(payload)), 1<<30); err != nil {
				return err
			}
			return w.(conversationstore.AttachmentWriter).CreateConversationAttachment(t.Context(), conversationstore.Attachment{
				OrganizationID: f.org,
				ProjectID:      f.project,
				ConversationID: convID,
				ID:             attID,
				PrincipalID:    hubfixture.AdminCredentialID,
				Name:           name,
				MIME:           mime,
				Size:           int64(len(payload)),
				ArtifactRef:    hubapi.NewID("legacyref"),
				ContentID:      contentID,
				CreatedAt:      at,
				ExpiresAt:      &expires,
			}, obj)
		}); err != nil {
			t.Fatal(err)
		}
		return conversation.AttachmentUpload{
			Attachment: conversation.Attachment{
				ID:   attID,
				Name: name,
				MIME: mime,
				Size: int64(len(payload)),
				URL:  conversations.ConversationAttachmentURL(f.org, f.project, convID, attID),
			},
			ExpiresAt: &expires,
		}, obj
	}
	pubNow := clock()
	pubMsg := conversations.ConversationMessageRecord{
		ID:             conversation.NewMessageID(),
		ConversationID: fixtures[1].id,
		Role:           conversation.RoleUser,
		Kind:           conversation.MessageText,
		Text:           "prepared message matching deleted attachment",
		Delivery:       conversation.DeliverySaved,
		Actor:          conversation.Actor{Kind: "human", PrincipalID: hubfixture.AdminCredentialID},
		CreatedAt:      pubNow,
		UpdatedAt:      pubNow,
	}
	pubBytes, err := conversations.MessageContent(pubMsg)
	if err != nil {
		t.Fatal(err)
	}
	matchingUpload, _ := seedLegacyPlainKeyAttachment(t, fixtures[1], fixtures[1].other, "matching-msg.json", "application/json", pubBytes)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, matchingUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	pubPlan := &conversations.ConversationPublicationPlan{
		Service:  sweeper1,
		Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
		Now:      pubNow,
		Prepared: conversations.PreparedConversationContents{},
		Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
	}
	preparedMsg, err := pubPlan.Message(t.Context(), pubMsg)
	if err != nil {
		t.Fatalf("prepare message: %v", err)
	}
	// Pause publication after Prepare and run the attachment sweep.
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep during prepared message publication = %d, %v; want 0", swept, err)
	}
	// Resume publication and commit the message.
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := pubPlan.RegisterPrepared(t.Context(), w, fixtures[1].org, pubNow); err != nil {
			return err
		}
		_, err := w.CreateMessage(t.Context(), conversations.ConversationMessageToStore(fixtures[1].org, preparedMsg))
		return err
	}); err != nil {
		t.Fatalf("commit prepared message: %v", err)
	}
	var stagedLeft int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='conversation-publication'`, fixtures[1].org).Scan(&stagedLeft); err != nil {
		t.Fatal(err)
	}
	if stagedLeft != 0 {
		t.Fatalf("leftover conversation-publication owners = %d; want 0", stagedLeft)
	}
	convResp := h.Request(t, http.MethodGet, fixtures[1].base+"/conversations/"+fixtures[1].id, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, convResp, http.StatusOK)
	var snapshot conversations.ConversationSnapshot
	hubfixture.Decode(t, convResp, &snapshot)
	foundPrepared := false
	for _, m := range snapshot.Messages {
		if m.ID == preparedMsg.ID && m.Text == pubMsg.Text {
			foundPrepared = true
			break
		}
	}
	if !foundPrepared {
		t.Fatalf("committed message %s not readable in snapshot: %+v", preparedMsg.ID, snapshot.Messages)
	}

	// Abandoned publication (clean release and crash expiry) releases its staged owner so the deleted attachment blob and charge are reclaimed once, and resuming the stale publisher is rejected.
	for _, mode := range []string{"released", "expired"} {
		abandonedNow := clock()
		abandonedMsg := conversations.ConversationMessageRecord{
			ID:             conversation.NewMessageID(),
			ConversationID: fixtures[1].id,
			Role:           conversation.RoleUser,
			Kind:           conversation.MessageText,
			Text:           "abandoned publication payload " + mode,
			Delivery:       conversation.DeliverySaved,
			Actor:          conversation.Actor{Kind: "human", PrincipalID: hubfixture.AdminCredentialID},
			CreatedAt:      abandonedNow,
			UpdatedAt:      abandonedNow,
		}
		abandonedPayload, err := conversations.MessageContent(abandonedMsg)
		if err != nil {
			t.Fatal(err)
		}
		collabBefore, _ := readCharges(t, fixtures[1].org)
		abandonedUpload, abandonedObj := seedLegacyPlainKeyAttachment(t, fixtures[1], fixtures[1].other, "abandoned-"+mode+".txt", "application/json", abandonedPayload)
		hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, abandonedUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
		abandonedPlan := &conversations.ConversationPublicationPlan{
			Service:  sweeper1,
			Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
			Now:      abandonedNow,
			Prepared: conversations.PreparedConversationContents{},
			Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
		}
		preparedAbandoned, err := abandonedPlan.Message(t.Context(), abandonedMsg)
		if err != nil {
			t.Fatalf("prepare abandoned %s payload: %v", mode, err)
		}
		if mode == "released" {
			abandonedPlan.ReleaseStaged(t.Context())
		} else {
			if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("sweep during active abandoned %s stage = %d, %v; want 0", mode, swept, err)
			}
			advanceClock(conversationstore.AttachmentReclaimLease)
		}
		if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
			t.Fatalf("sweep after abandoned %s publication = %d, %v; want 1", mode, swept, err)
		}
		if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
			t.Fatalf("replayed sweep after abandoned %s publication = %d, %v; want 0", mode, swept, err)
		}
		if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), abandonedObj.Reference); err == nil {
			t.Fatalf("abandoned %s blob remained readable after reclaim", mode)
		}
		if collabAfter, _ := readCharges(t, fixtures[1].org); collabAfter != collabBefore {
			t.Fatalf("abandoned %s charge = %d; want %d", mode, collabAfter, collabBefore)
		}
		var abandonedOwners int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='conversation-publication'`, fixtures[1].org).Scan(&abandonedOwners); err != nil {
			t.Fatal(err)
		}
		if abandonedOwners != 0 {
			t.Fatalf("leftover conversation-publication owners after %s = %d; want 0", mode, abandonedOwners)
		}
		if mode == "expired" {
			commitErr := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
				if err := abandonedPlan.RegisterPrepared(t.Context(), w, fixtures[1].org, clock()); err != nil {
					return err
				}
				_, err := w.CreateMessage(t.Context(), conversations.ConversationMessageToStore(fixtures[1].org, preparedAbandoned))
				return err
			})
			if !errors.Is(commitErr, corestore.ErrRevisionConflict) {
				t.Fatalf("resumed expired publication commit err = %v; want ErrRevisionConflict", commitErr)
			}
			var recreatedArchives int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_objects WHERE organization_id=$1 AND id=$2`, fixtures[1].org, abandonedObj.ArchiveID).Scan(&recreatedArchives); err != nil {
				t.Fatal(err)
			}
			if recreatedArchives != 0 {
				t.Fatalf("expired publication commit recreated archive_objects = %d; want 0", recreatedArchives)
			}
		}
	}

	// Interrupted publication of a unique message payload with no matching attachment recovers its staged owner and archive usage after expiry.
	uniqueCollabBefore, uniqueArchiveBefore := readCharges(t, fixtures[1].org)
	uniquePlan := &conversations.ConversationPublicationPlan{
		Service:  sweeper1,
		Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
		Now:      clock(),
		Prepared: conversations.PreparedConversationContents{},
		Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
	}
	uniqueRef, err := uniquePlan.Prepare(t.Context(), []byte("interrupted unique message payload without attachment"))
	if err != nil {
		t.Fatalf("prepare unique payload: %v", err)
	}
	uniqueArchiveID := conversations.ContentArchiveID(string(fixtures[1].org), uniqueRef)
	if _, archiveDuring := readCharges(t, fixtures[1].org); archiveDuring <= uniqueArchiveBefore {
		t.Fatalf("archive usage during staged unique publication = %d; want > %d", archiveDuring, uniqueArchiveBefore)
	}
	if _, err := sweeper1.SweepAttachments(t.Context()); err != nil {
		t.Fatalf("sweep before unique publication expiry: %v", err)
	}
	var activeUniqueOwners int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind='conversation-publication'`, fixtures[1].org, uniqueArchiveID).Scan(&activeUniqueOwners); err != nil {
		t.Fatal(err)
	}
	if activeUniqueOwners != 1 {
		t.Fatalf("active unique publication owners before expiry = %d; want 1", activeUniqueOwners)
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	if _, err := sweeper1.SweepAttachments(t.Context()); err != nil {
		t.Fatalf("sweep after unique publication expiry: %v", err)
	}
	var uniqueOwnersAfter, uniqueArchivesAfter int
	if err := admin.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2),(SELECT count(*) FROM archive_objects WHERE organization_id=$1 AND id=$2)`, fixtures[1].org, uniqueArchiveID).Scan(&uniqueOwnersAfter, &uniqueArchivesAfter); err != nil {
		t.Fatal(err)
	}
	if uniqueOwnersAfter != 0 || uniqueArchivesAfter != 0 {
		t.Fatalf("expired unique publication remaining = (owners=%d, archives=%d); want (0,0)", uniqueOwnersAfter, uniqueArchivesAfter)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), uniqueRef); err == nil {
		t.Fatal("expired unique publication blob remained readable")
	}
	if collabAfter, archiveAfter := readCharges(t, fixtures[1].org); collabAfter != uniqueCollabBefore || archiveAfter != uniqueArchiveBefore {
		t.Fatalf("charges after unique publication expiry = (%d, %d); want (%d, %d)", collabAfter, archiveAfter, uniqueCollabBefore, uniqueArchiveBefore)
	}
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
		return uniquePlan.RegisterPrepared(t.Context(), w, fixtures[1].org, clock())
	}); !errors.Is(err, corestore.ErrRevisionConflict) {
		t.Fatalf("resumed unique expired publication err = %v; want ErrRevisionConflict", err)
	}

	// Releasing or expiring the sole staging owner on an archive referenced only by an ownerless live typed conversation message preserves its metadata and readability.
	for _, mode := range []string{"released", "expired"} {
		liveNow := clock()
		liveMsg := conversations.ConversationMessageRecord{
			ID:             conversation.NewMessageID(),
			ConversationID: fixtures[1].id,
			Role:           conversation.RoleUser,
			Kind:           conversation.MessageText,
			Text:           "ownerless live message surviving stage " + mode,
			Delivery:       conversation.DeliverySaved,
			Actor:          conversation.Actor{Kind: "human", PrincipalID: hubfixture.AdminCredentialID},
			CreatedAt:      liveNow,
			UpdatedAt:      liveNow,
		}
		liveBytes, err := conversations.MessageContent(liveMsg)
		if err != nil {
			t.Fatal(err)
		}
		livePlan := &conversations.ConversationPublicationPlan{
			Service:  sweeper1,
			Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
			Now:      liveNow,
			Prepared: conversations.PreparedConversationContents{},
			Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
		}
		preparedLive, err := livePlan.Message(t.Context(), liveMsg)
		if err != nil {
			t.Fatalf("prepare ownerless live message (%s): %v", mode, err)
		}
		if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := livePlan.RegisterPrepared(t.Context(), w, fixtures[1].org, liveNow); err != nil {
				return err
			}
			_, err := w.CreateMessage(t.Context(), conversations.ConversationMessageToStore(fixtures[1].org, preparedLive))
			return err
		}); err != nil {
			t.Fatalf("commit ownerless live message (%s): %v", mode, err)
		}
		livePlan.MarkCommitted()
		liveContentID := preparedLive.ContentID
		var liveArchiveID string
		var liveCompressedSize int64
		if err := admin.QueryRowContext(t.Context(), `SELECT archive_id,compressed_size FROM conversation_content_objects WHERE organization_id=$1 AND id=$2`, fixtures[1].org, liveContentID).Scan(&liveArchiveID, &liveCompressedSize); err != nil {
			t.Fatalf("lookup live content object (%s): %v", mode, err)
		}
		if _, err := admin.ExecContext(t.Context(), `DELETE FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2`, fixtures[1].org, liveArchiveID); err != nil {
			t.Fatalf("strip archive owners for ownerless live message (%s): %v", mode, err)
		}
		if _, err := admin.ExecContext(t.Context(), `UPDATE archive_usage_counters SET compressed_bytes=compressed_bytes-$2 WHERE organization_id=$1`, fixtures[1].org, liveCompressedSize); err != nil {
			t.Fatalf("rebalance archive usage for ownerless live message (%s): %v", mode, err)
		}
		var liveOwnersBefore int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2`, fixtures[1].org, liveArchiveID).Scan(&liveOwnersBefore); err != nil {
			t.Fatal(err)
		}
		if liveOwnersBefore != 0 {
			t.Fatalf("live message archive owners before restage (%s) = %d; want 0", mode, liveOwnersBefore)
		}
		liveCollabBefore, liveArchiveBefore := readCharges(t, fixtures[1].org)
		dupPlan := &conversations.ConversationPublicationPlan{
			Service:  sweeper1,
			Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
			Now:      clock(),
			Prepared: conversations.PreparedConversationContents{},
			Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
		}
		dupRef, err := dupPlan.Prepare(t.Context(), liveBytes)
		if err != nil {
			t.Fatalf("stage duplicate content (%s): %v", mode, err)
		}
		if gotID := conversations.ContentArchiveID(string(fixtures[1].org), dupRef); gotID != liveContentID {
			t.Fatalf("duplicate stage content id (%s) = %s; want %s", mode, gotID, liveContentID)
		}
		var soleOwners int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2`, fixtures[1].org, liveArchiveID).Scan(&soleOwners); err != nil {
			t.Fatal(err)
		}
		if soleOwners != 1 {
			t.Fatalf("staging archive owners (%s) = %d; want 1", mode, soleOwners)
		}
		if mode == "released" {
			dupPlan.ReleaseStaged(t.Context())
		} else {
			advanceClock(conversationstore.AttachmentReclaimLease)
			if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("sweep expiring sole staging owner (%s) = %d, %v; want 0", mode, swept, err)
			}
		}
		if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
			t.Fatalf("replayed sweep after sole staging owner cleanup (%s) = %d, %v; want 0", mode, swept, err)
		}
		var ownersAfter, archivesAfter, contentsAfter int
		if err := admin.QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2),
			(SELECT count(*) FROM archive_objects WHERE organization_id=$1 AND id=$2),
			(SELECT count(*) FROM conversation_content_objects WHERE organization_id=$1 AND id=$3)`,
			fixtures[1].org, liveArchiveID, liveContentID).Scan(&ownersAfter, &archivesAfter, &contentsAfter); err != nil {
			t.Fatal(err)
		}
		if ownersAfter != 0 || archivesAfter != 1 || contentsAfter != 1 {
			t.Fatalf("live message archive state after %s cleanup = (owners=%d, archives=%d, contents=%d); want (0, 1, 1)", mode, ownersAfter, archivesAfter, contentsAfter)
		}
		if stored, err := objects.ReadContent(t.Context(), string(fixtures[1].org), dupRef); err != nil || !bytes.Equal(stored, liveBytes) {
			t.Fatalf("live message blob unreadable after %s cleanup: %q, %v", mode, stored, err)
		}
		if collabAfter, archiveAfter := readCharges(t, fixtures[1].org); collabAfter != liveCollabBefore || archiveAfter != liveArchiveBefore {
			t.Fatalf("charges after %s sole-stage cleanup = (%d, %d); want (%d, %d)", mode, collabAfter, archiveAfter, liveCollabBefore, liveArchiveBefore)
		}
		liveResp := h.Request(t, http.MethodGet, fixtures[1].base+"/conversations/"+fixtures[1].id, h.AdminToken(), nil)
		hubfixture.RequireStatus(t, liveResp, http.StatusOK)
		var liveSnapshot conversations.ConversationSnapshot
		hubfixture.Decode(t, liveResp, &liveSnapshot)
		foundLive := false
		for _, m := range liveSnapshot.Messages {
			if m.ID == liveMsg.ID && m.Text == liveMsg.Text {
				foundLive = true
				break
			}
		}
		if !foundLive {
			t.Fatalf("live message %s unreadable in snapshot after %s cleanup", liveMsg.ID, mode)
		}
	}

	// Cancelled in-flight delete preserves the reclaim fence so an identical upload is rejected until the delayed delete finishes and the lease expires.
	cancelledCollabBefore, _ := readCharges(t, fixtures[1].org)
	cancelledPayload := []byte("cancelled inflight delete payload")
	cancelledUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "cancelled.txt", "text/plain", cancelledPayload)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, cancelledUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	deleteStarted := make(chan struct{})
	resumeDelete := make(chan struct{})
	deliveryDone := make(chan struct{})
	delayed := &delayedDeleteContents{
		base:    objects,
		started: deleteStarted,
		resume:  resumeDelete,
		done:    deliveryDone,
	}
	delayedSweeper := newConversationSweeperWithContents(repository, fixtures[1].org, clock, delayed)
	sweepCtx, cancelSweep := context.WithCancel(t.Context())
	sweepDone := make(chan error, 1)
	var sweepWG sync.WaitGroup
	sweepWG.Go(func() {
		_, err := delayedSweeper.SweepAttachments(sweepCtx)
		sweepDone <- err
	})
	t.Cleanup(func() {
		cancelSweep()
		select {
		case <-resumeDelete:
		default:
			close(resumeDelete)
		}
		sweepWG.Wait()
		delayed.wait()
	})
	select {
	case <-deleteStarted:
	case err := <-sweepDone:
		t.Fatalf("sweep exited before starting delete: %v", err)
	}
	cancelSweep()
	if err := <-sweepDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sweep err = %v; want context.Canceled", err)
	}
	reuploadDuringInflight := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "cancelled.txt", "text/plain", cancelledPayload, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, reuploadDuringInflight, http.StatusConflict)
	// Keep the first storage delete in flight across lease expiry, takeover, and identical re-upload; releasing it afterwards must not delete the accepted upload's bytes.
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after delayed delete lease expiry = %d, %v; want 1", swept, err)
	}
	if collab, _ := readCharges(t, fixtures[1].org); collab != cancelledCollabBefore {
		t.Fatalf("charge after delayed delete reclaim = %d; want %d", collab, cancelledCollabBefore)
	}
	acceptedUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "cancelled.txt", "text/plain", cancelledPayload)
	close(resumeDelete)
	<-deliveryDone
	acceptedRead := h.Request(t, http.MethodGet, acceptedUpload.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, acceptedRead, http.StatusOK)
	if !bytes.Equal(acceptedRead.Body.Bytes(), cancelledPayload) {
		t.Fatalf("accepted attachment bytes = %q; want %q", acceptedRead.Body.Bytes(), cancelledPayload)
	}

	// Delayed delete of a legacy deterministic-key attachment must not delete a subsequently published message with matching bytes.
	legacyMsg := conversations.ConversationMessageRecord{Role: conversation.RoleUser, Text: "legacy delayed delete message"}
	legacyPayload, err := conversations.MessageContent(legacyMsg)
	if err != nil {
		t.Fatal(err)
	}
	legacyRef, err := objects.PublishContent(t.Context(), string(fixtures[1].org), legacyPayload)
	if err != nil {
		t.Fatal(err)
	}
	if legacyRef.ExecutionScoped(string(fixtures[1].org)) {
		t.Fatalf("legacy fixture key %q unexpectedly scoped", legacyRef.Key)
	}
	legacyCollabBefore, _ := readCharges(t, fixtures[1].org)
	legacyAttachmentID := conversation.NewAttachmentID()
	legacyExpires := clock().Add(conversation.AttachmentTTL)
	legacyContentID := conversations.ContentArchiveID(string(fixtures[1].org), legacyRef)
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
		owner := w.(conversationstore.AttachmentWriter)
		if err := w.LockArchiveAccounting(t.Context()); err != nil {
			return err
		}
		if _, err := w.AdjustCollaborationBytes(t.Context(), int64(len(legacyPayload)), 1<<30); err != nil {
			return err
		}
		return owner.CreateConversationAttachment(t.Context(), conversationstore.Attachment{
			OrganizationID: fixtures[1].org,
			ProjectID:      fixtures[1].project,
			ConversationID: fixtures[1].id,
			ID:             legacyAttachmentID,
			PrincipalID:    hubfixture.AdminCredentialID,
			Name:           "legacy.json",
			MIME:           "application/json",
			Size:           int64(len(legacyPayload)),
			ArtifactRef:    hubapi.NewID("legacy"),
			ContentID:      legacyContentID,
			CreatedAt:      clock(),
			ExpiresAt:      &legacyExpires,
		}, conversationstore.ContentObject{
			OrganizationID: fixtures[1].org,
			ID:             legacyContentID,
			Reference:      legacyRef,
			CreatedAt:      clock(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, fixtures[1].base+"/conversations/"+fixtures[1].id+"/attachments/"+legacyAttachmentID, h.AdminToken(), nil), http.StatusNoContent)
	legacyDeleteStarted := make(chan struct{})
	legacyResumeDelete := make(chan struct{})
	legacyDeliveryDone := make(chan struct{})
	legacyDelayed := &delayedDeleteContents{
		base:    objects,
		started: legacyDeleteStarted,
		resume:  legacyResumeDelete,
		done:    legacyDeliveryDone,
	}
	legacySweeper := newConversationSweeperWithContents(repository, fixtures[1].org, clock, legacyDelayed)
	legacySweepCtx, cancelLegacySweep := context.WithCancel(t.Context())
	legacySweepDone := make(chan error, 1)
	var legacySweepWG sync.WaitGroup
	legacySweepWG.Go(func() {
		_, err := legacySweeper.SweepAttachments(legacySweepCtx)
		legacySweepDone <- err
	})
	t.Cleanup(func() {
		cancelLegacySweep()
		select {
		case <-legacyResumeDelete:
		default:
			close(legacyResumeDelete)
		}
		legacySweepWG.Wait()
		legacyDelayed.wait()
	})
	select {
	case <-legacyDeleteStarted:
	case err := <-legacySweepDone:
		t.Fatalf("legacy sweep exited before starting delete: %v", err)
	}
	cancelLegacySweep()
	if err := <-legacySweepDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled legacy sweep err = %v; want context.Canceled", err)
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	var takeoverPlan conversationstore.AttachmentReclaimPlan
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Background, func(w tenantstore.Writer) error {
		maintenance := w.(conversationstore.AttachmentMaintenanceWriter)
		if _, err := maintenance.LockRetainedAttachmentConversation(t.Context(), fixtures[1].project, fixtures[1].id); err != nil {
			return err
		}
		var err error
		takeoverPlan, err = maintenance.PlanDeletedConversationAttachmentReclaim(t.Context(), fixtures[1].project, fixtures[1].id, legacyAttachmentID, clock().UTC().Truncate(time.Microsecond))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if takeoverPlan.Delete == nil {
		t.Fatal("takeover reclaim did not plan legacy blob delete")
	}
	if err := objects.DeleteContent(t.Context(), string(fixtures[1].org), *takeoverPlan.Delete); err != nil {
		t.Fatal(err)
	}
	finalizeReady := make(chan struct{})
	releaseFinalize := make(chan struct{})
	var closeReleaseFinalize sync.Once
	releaseFinalizeOnce := func() {
		closeReleaseFinalize.Do(func() { close(releaseFinalize) })
	}
	finalizeErrCh := make(chan error, 1)
	var finalizeDone bool
	var finalizeWG sync.WaitGroup
	finalizeWG.Go(func() {
		finalizeErrCh <- repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Background, func(w tenantstore.Writer) error {
			maintenance := w.(conversationstore.AttachmentMaintenanceWriter)
			if _, err := maintenance.LockRetainedAttachmentConversation(t.Context(), fixtures[1].project, fixtures[1].id); err != nil {
				return err
			}
			var err error
			finalizeDone, err = maintenance.FinalizeDeletedConversationAttachmentReclaim(t.Context(), fixtures[1].project, fixtures[1].id, legacyAttachmentID, takeoverPlan.LeaseStartedAt)
			if err != nil {
				return err
			}
			close(finalizeReady)
			select {
			case <-releaseFinalize:
			case <-t.Context().Done():
				return t.Context().Err()
			}
			return nil
		})
	})
	t.Cleanup(func() {
		releaseFinalizeOnce()
		finalizeWG.Wait()
	})
	select {
	case <-finalizeReady:
	case err := <-finalizeErrCh:
		t.Fatalf("takeover finalize exited before holding lock: %v", err)
	}
	legacyPubPlan := &conversations.ConversationPublicationPlan{
		Service:  sweeper1,
		Record:   conversations.ConversationRecord{OrganizationID: fixtures[1].org, ProjectID: fixtures[1].project, ID: fixtures[1].id},
		Now:      clock(),
		Prepared: conversations.PreparedConversationContents{},
		Reads:    &conversations.ConversationArchiveReads{Content: map[string][]byte{}},
	}
	t.Cleanup(func() { legacyPubPlan.ReleaseStaged(context.Background()) })
	type legacyPrepareResult struct {
		ref attachment.ArchiveReference
		err error
	}
	legacyPrepareCh := make(chan legacyPrepareResult, 1)
	var legacyPrepareWG sync.WaitGroup
	legacyPrepareWG.Go(func() {
		ref, err := legacyPubPlan.Prepare(t.Context(), legacyPayload)
		legacyPrepareCh <- legacyPrepareResult{ref: ref, err: err}
	})
	t.Cleanup(func() {
		releaseFinalizeOnce()
		legacyPrepareWG.Wait()
	})
	testenv.WaitUntil(t, t.Context(), func() error {
		if len(legacyPrepareCh) > 0 {
			return nil
		}
		var waiting bool
		if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting); err != nil {
			return err
		}
		if !waiting {
			return errors.New("waiting for message publication to block on reclaim finalization lock")
		}
		return nil
	})
	releaseFinalizeOnce()
	if err := <-finalizeErrCh; err != nil || !finalizeDone {
		t.Fatalf("takeover finalize after legacy delayed delete = %v, %v; want true, nil", finalizeDone, err)
	}
	preparedLegacy := <-legacyPrepareCh
	if preparedLegacy.err != nil {
		t.Fatalf("prepare replacement message matching legacy key: %v", preparedLegacy.err)
	}
	legacyPubRef := preparedLegacy.ref
	if collab, _ := readCharges(t, fixtures[1].org); collab != legacyCollabBefore+legacyPubRef.CompressedSize {
		t.Fatalf("charge after legacy delayed delete reclaim and replacement prepare = %d; want %d", collab, legacyCollabBefore+legacyPubRef.CompressedSize)
	}
	if !legacyPubRef.ExecutionScoped(string(fixtures[1].org)) || legacyPubRef.Key == legacyRef.Key {
		t.Fatalf("replacement message key = %q; want scoped key distinct from %q", legacyPubRef.Key, legacyRef.Key)
	}
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Serving, func(w tenantstore.Writer) error {
		return legacyPubPlan.RegisterPrepared(t.Context(), w, fixtures[1].org, clock())
	}); err != nil {
		t.Fatalf("commit replacement message matching legacy key: %v", err)
	}
	legacyPubPlan.MarkCommitted()
	close(legacyResumeDelete)
	<-legacyDeliveryDone
	storedLegacyMsg, err := objects.ReadContent(t.Context(), string(fixtures[1].org), legacyPubRef)
	if err != nil || !bytes.Equal(storedLegacyMsg, legacyPayload) {
		t.Fatalf("replacement message after legacy delayed delete = %q, %v; want %q", storedLegacyMsg, err, legacyPayload)
	}

	// A content store without scoped-key publishing support does not adopt an existing execution-scoped archive key.
	plainMatchPayload := []byte("existing scoped archive matched by plain store")
	scopedSeed := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "scoped-seed.txt", "text/plain", plainMatchPayload)
	scopedSeedObj := readContentObject(t, fixtures[1], fixtures[1].id, scopedSeed.ID)
	if !scopedSeedObj.Reference.ExecutionScoped(string(fixtures[1].org)) {
		t.Fatalf("seed archive key %q is not execution-scoped", scopedSeedObj.Reference.Key)
	}
	plainServer := newAttachmentServer(repository, plainOnlyContents{base: objects}, fixtures[1].org, clock)
	plainScope := hubauth.Input{Organization: fixtures[1].org, Project: fixtures[1].project, Credential: hubauth.Credential{ID: hubfixture.AdminCredentialID}}
	rawPlainUpload, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-match.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainMatchPayload,
	})
	if err != nil {
		t.Fatalf("plain store upload matching scoped archive: %v", err)
	}
	var plainUploaded conversation.AttachmentUpload
	if err := json.Unmarshal(rawPlainUpload, &plainUploaded); err != nil {
		t.Fatal(err)
	}
	_, plainReadBytes, err := plainServer.ReadAttachmentPG(t.Context(), plainScope, fixtures[1].id, plainUploaded.ID)
	if err != nil || !bytes.Equal(plainReadBytes, plainMatchPayload) {
		t.Fatalf("plain store read = %q, %v; want %q", plainReadBytes, err, plainMatchPayload)
	}

	// Plain content store (DeleteContent without ArchiveContentReferencePublisher) safely reclaims deleted blobs, refunds once, and preserves concurrent replacements.
	plainCollabBefore, plainArchiveBefore := readCharges(t, fixtures[1].org)
	plainPayload := []byte("plain-only safe reclaim payload")
	rawPlainReclaimUpload, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-reclaim.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainPayload,
	})
	if err != nil {
		t.Fatalf("plain store reclaim upload: %v", err)
	}
	var plainReclaimUploaded conversation.AttachmentUpload
	if err := json.Unmarshal(rawPlainReclaimUpload, &plainReclaimUploaded); err != nil {
		t.Fatal(err)
	}
	plainReclaimObj := readContentObject(t, fixtures[1], fixtures[1].id, plainReclaimUploaded.ID)
	if collab, _ := readCharges(t, fixtures[1].org); collab != plainCollabBefore+int64(len(plainPayload)) {
		t.Fatalf("plain store charged collaboration bytes = %d; want %d", collab, plainCollabBefore+int64(len(plainPayload)))
	}
	if _, err := plainServer.CommandDeleteAttachment(t.Context(), plainScope, fixtures[1].id, plainReclaimUploaded.ID); err != nil {
		t.Fatalf("plain store delete: %v", err)
	}
	plainContents := plainOnlyContents{base: objects}
	plainSweeper := newConversationSweeperWithContents(repository, fixtures[1].org, clock, plainContents)
	if swept, err := plainSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("plain store reclaim sweep = %d, %v; want 1, nil", swept, err)
	}
	if _, err := plainContents.ReadContent(t.Context(), string(fixtures[1].org), plainReclaimObj.Reference); err == nil {
		t.Fatalf("plain store reclaimed blob %s remained readable", plainReclaimObj.Reference.Key)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != plainCollabBefore || arch != plainArchiveBefore {
		t.Fatalf("plain store post-reclaim charges = (%d, %d); want (%d, %d)", collab, arch, plainCollabBefore, plainArchiveBefore)
	}
	if swept, err := plainSweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("plain store replayed reclaim sweep = %d, %v; want 0, nil", swept, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != plainCollabBefore || arch != plainArchiveBefore {
		t.Fatalf("plain store post-replay charges = (%d, %d); want (%d, %d)", collab, arch, plainCollabBefore, plainArchiveBefore)
	}

	// Plain content store concurrent replacement: upload during active reclaim lease is fenced; replacement after reclaim or before sweep remains readable.
	rawPlainRaceOrig, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-race-orig.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainPayload,
	})
	if err != nil {
		t.Fatalf("plain store race original upload: %v", err)
	}
	var plainRaceOrig conversation.AttachmentUpload
	if err := json.Unmarshal(rawPlainRaceOrig, &plainRaceOrig); err != nil {
		t.Fatal(err)
	}
	if _, err := plainServer.CommandDeleteAttachment(t.Context(), plainScope, fixtures[1].id, plainRaceOrig.ID); err != nil {
		t.Fatalf("plain store race original delete: %v", err)
	}
	var plainLeasePlan conversationstore.AttachmentReclaimPlan
	if err := repository.WriteTenant(t.Context(), fixtures[1].org, corestore.Background, func(w tenantstore.Writer) error {
		maintenance := w.(conversationstore.AttachmentMaintenanceWriter)
		if _, err := maintenance.LockRetainedAttachmentConversation(t.Context(), fixtures[1].project, fixtures[1].id); err != nil {
			return err
		}
		var err error
		plainLeasePlan, err = maintenance.PlanDeletedConversationAttachmentReclaim(t.Context(), fixtures[1].project, fixtures[1].id, plainRaceOrig.ID, clock().UTC().Truncate(time.Microsecond))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if plainLeasePlan.Delete == nil {
		t.Fatal("plain store reclaim lease did not plan blob delete")
	}
	if _, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-race-fenced.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainPayload,
	}); err == nil {
		t.Fatal("plain store replacement upload succeeded while reclaim lease was active")
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := plainSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("plain store takeover sweep = %d, %v; want 1, nil", swept, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != plainCollabBefore || arch != plainArchiveBefore {
		t.Fatalf("plain store post-takeover charges = (%d, %d); want (%d, %d)", collab, arch, plainCollabBefore, plainArchiveBefore)
	}
	rawPlainRepl, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-race-repl.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainPayload,
	})
	if err != nil {
		t.Fatalf("plain store replacement upload after reclaim: %v", err)
	}
	var plainRepl conversation.AttachmentUpload
	if err := json.Unmarshal(rawPlainRepl, &plainRepl); err != nil {
		t.Fatal(err)
	}
	if _, err := plainServer.CommandDeleteAttachment(t.Context(), plainScope, fixtures[1].id, plainRepl.ID); err != nil {
		t.Fatalf("plain store delete first replacement: %v", err)
	}
	rawPlainRepl2, err := plainServer.CommandUploadAttachment(t.Context(), plainScope, fixtures[1].id, conversations.ConversationAttachmentUpload{
		Name:    "plain-race-repl-2.txt",
		Media:   "text/plain",
		Key:     hubapi.NewID("plain"),
		Content: plainPayload,
	})
	if err != nil {
		t.Fatalf("plain store second replacement upload: %v", err)
	}
	var plainRepl2 conversation.AttachmentUpload
	if err := json.Unmarshal(rawPlainRepl2, &plainRepl2); err != nil {
		t.Fatal(err)
	}
	if swept, err := plainSweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("plain store shared-row cleanup sweep = %d, %v; want 1, nil", swept, err)
	}
	_, plainReplBytes, err := plainServer.ReadAttachmentPG(t.Context(), plainScope, fixtures[1].id, plainRepl2.ID)
	if err != nil || !bytes.Equal(plainReplBytes, plainPayload) {
		t.Fatalf("plain store live replacement read = %q, %v; want %q", plainReplBytes, err, plainPayload)
	}

	// Duplicate upload rejected on revision conflict releases its conversation-upload reservation so deleting the original attachment reclaims bytes and charges.
	revConflictCollabBefore, revConflictArchiveBefore := readCharges(t, fixtures[1].org)
	revConflictPayload := []byte("revision conflict duplicate upload payload")
	revConflictOrig := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "rev-orig.txt", "text/plain", revConflictPayload)
	revConflictObj := readContentObject(t, fixtures[1], fixtures[1].id, revConflictOrig.ID)
	var revConflictBumped sync.Once
	var revBumpErr error
	objects.setAfterPublish(func(key string) {
		if key != revConflictObj.Reference.Key {
			return
		}
		revConflictBumped.Do(func() {
			_, revBumpErr = admin.ExecContext(t.Context(), `UPDATE conversations SET revision=revision+1 WHERE organization_id=$1 AND project_id=$2 AND id=$3`, fixtures[1].org, fixtures[1].project, fixtures[1].id)
		})
	})
	revConflictDup := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "rev-dup.txt", "text/plain", revConflictPayload, hubapi.NewID("idem"))
	objects.setAfterPublish(nil)
	if revBumpErr != nil {
		t.Fatal(revBumpErr)
	}
	hubfixture.RequireStatus(t, revConflictDup, http.StatusConflict)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, revConflictOrig.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("first sweep after rejected duplicate upload = %d, %v; want 1", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("second sweep after rejected duplicate upload = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), revConflictObj.Reference); err == nil {
		t.Fatal("blob pinned by rejected duplicate upload remained readable")
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != revConflictCollabBefore || arch != revConflictArchiveBefore {
		t.Fatalf("charges after rejected duplicate upload reclaim = (%d, %d); want (%d, %d)", collab, arch, revConflictCollabBefore, revConflictArchiveBefore)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, revConflictObj.ID, revConflictObj.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("refs after rejected duplicate upload reclaim = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}

	// Previously unseen upload rejected on revision conflict after PublishPayloadReference keeps its archive row and staging owner discoverable until blob deletion succeeds, survives a failed delete attempt, and reclaims key, references, and charges on retry and replay without affecting the second tenant.
	unseenCollabBefore, unseenArchiveBefore := readCharges(t, fixtures[1].org)
	otherTenantCollabBefore, otherTenantArchiveBefore := readCharges(t, fixtures[0].org)
	unseenPayload := []byte("revision conflict unseen upload payload")
	unseenPrepared, _, err := attachment.PrepareArchive(string(fixtures[1].org), 1, bytes.NewReader(unseenPayload))
	if err != nil {
		t.Fatal(err)
	}
	var unseenKey string
	var unseenBumpOnce sync.Once
	var unseenBumpErr error
	objects.setAfterPublish(func(key string) {
		if !strings.HasSuffix(key, "/"+unseenPrepared.SHA256) {
			return
		}
		unseenBumpOnce.Do(func() {
			unseenKey = key
			_, unseenBumpErr = admin.ExecContext(t.Context(), `UPDATE conversations SET revision=revision+1 WHERE organization_id=$1 AND project_id=$2 AND id=$3`, fixtures[1].org, fixtures[1].project, fixtures[1].id)
		})
	})
	unseenConflictResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "rev-unseen.txt", "text/plain", unseenPayload, hubapi.NewID("idem"))
	objects.setAfterPublish(nil)
	if unseenBumpErr != nil {
		t.Fatal(unseenBumpErr)
	}
	hubfixture.RequireStatus(t, unseenConflictResp, http.StatusConflict)
	if unseenKey == "" {
		t.Fatal("unseen upload did not publish payload before revision conflict")
	}
	unseenRef := unseenPrepared
	unseenRef.Key = unseenKey
	unseenArchiveID := conversations.ContentArchiveID(string(fixtures[1].org), unseenRef)
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[1].org), unseenRef); err != nil || !bytes.Equal(stored, unseenPayload) {
		t.Fatalf("unseen published blob unreadable after conflict: %q, %v", stored, err)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, unseenArchiveID, unseenArchiveID); att != 0 || own != 1 || cnt != 0 || arc != 1 {
		t.Fatalf("unseen conflict refs before sweep = (%d,%d,%d,%d); want (0,1,0,1)", att, own, cnt, arc)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != unseenCollabBefore || arch != unseenArchiveBefore+unseenRef.CompressedSize {
		t.Fatalf("unseen conflict charges before sweep = (%d, %d); want (%d, %d)", collab, arch, unseenCollabBefore, unseenArchiveBefore+unseenRef.CompressedSize)
	}
	stagingDeleteErr := errors.New("transient staging delete failure")
	objects.setOnDelete(func(key string) error {
		if key == unseenRef.Key {
			return stagingDeleteErr
		}
		return nil
	})
	if _, err := sweeper1.SweepAttachments(t.Context()); !errors.Is(err, stagingDeleteErr) {
		t.Fatalf("sweep with failing staging delete err = %v; want %v", err, stagingDeleteErr)
	}
	objects.setOnDelete(nil)
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[1].org), unseenRef); err != nil || !bytes.Equal(stored, unseenPayload) {
		t.Fatalf("unseen blob missing after failed delete: %q, %v", stored, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != unseenCollabBefore || arch != unseenArchiveBefore+unseenRef.CompressedSize {
		t.Fatalf("unseen conflict charges after failed delete = (%d, %d); want (%d, %d)", collab, arch, unseenCollabBefore, unseenArchiveBefore+unseenRef.CompressedSize)
	}
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("retry sweep after unseen conflict delete failure = %d, %v; want 0", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed sweep after unseen conflict reclaim = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), unseenRef); err == nil {
		t.Fatal("unseen blob remained readable after staging reclaim")
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, unseenArchiveID, unseenArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("unseen conflict refs after reclaim = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != unseenCollabBefore || arch != unseenArchiveBefore {
		t.Fatalf("unseen conflict charges after reclaim = (%d, %d); want (%d, %d)", collab, arch, unseenCollabBefore, unseenArchiveBefore)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != otherTenantCollabBefore || arch != otherTenantArchiveBefore {
		t.Fatalf("other tenant charges after unseen conflict reclaim = (%d, %d); want (%d, %d)", collab, arch, otherTenantCollabBefore, otherTenantArchiveBefore)
	}

	// Retrying a previously unseen payload with the same idempotency key after a revision conflict reuses the original key without stranding a second blob, survives sweep while live, and reclaims cleanly after deletion and replay.
	unseenRetryCollabBefore, unseenRetryArchiveBefore := readCharges(t, fixtures[1].org)
	unseenRetryPayload := []byte("revision conflict unseen retry payload")
	unseenRetryIdemKey := hubapi.NewID("idem")
	unseenRetryPrepared, _, err := attachment.PrepareArchive(string(fixtures[1].org), 1, bytes.NewReader(unseenRetryPayload))
	if err != nil {
		t.Fatal(err)
	}
	var unseenRetryFirstKey string
	var unseenRetryBumpOnce sync.Once
	var unseenRetryBumpErr error
	objects.setAfterPublish(func(key string) {
		if !strings.HasSuffix(key, "/"+unseenRetryPrepared.SHA256) {
			return
		}
		unseenRetryBumpOnce.Do(func() {
			unseenRetryFirstKey = key
			_, unseenRetryBumpErr = admin.ExecContext(t.Context(), `UPDATE conversations SET revision=revision+1 WHERE organization_id=$1 AND project_id=$2 AND id=$3`, fixtures[1].org, fixtures[1].project, fixtures[1].id)
		})
	})
	unseenRetryFirstResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "rev-retry.txt", "text/plain", unseenRetryPayload, unseenRetryIdemKey)
	objects.setAfterPublish(nil)
	if unseenRetryBumpErr != nil {
		t.Fatal(unseenRetryBumpErr)
	}
	hubfixture.RequireStatus(t, unseenRetryFirstResp, http.StatusConflict)
	if unseenRetryFirstKey == "" {
		t.Fatal("unseen retry upload did not publish payload before revision conflict")
	}
	unseenRetrySecondResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "rev-retry.txt", "text/plain", unseenRetryPayload, unseenRetryIdemKey)
	hubfixture.RequireStatus(t, unseenRetrySecondResp, http.StatusCreated)
	var unseenRetryUpload conversation.AttachmentUpload
	hubfixture.Decode(t, unseenRetrySecondResp, &unseenRetryUpload)
	unseenRetryObj := readContentObject(t, fixtures[1], fixtures[1].id, unseenRetryUpload.ID)
	if unseenRetryObj.Reference.Key != unseenRetryFirstKey {
		t.Fatalf("retried unseen upload key = %s; want original key %s", unseenRetryObj.Reference.Key, unseenRetryFirstKey)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep with live retried attachment = %d, %v; want 0", swept, err)
	}
	unseenRetryRead := h.Request(t, http.MethodGet, unseenRetryUpload.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, unseenRetryRead, http.StatusOK)
	if !bytes.Equal(unseenRetryRead.Body.Bytes(), unseenRetryPayload) {
		t.Fatalf("live retried attachment bytes = %q; want %q", unseenRetryRead.Body.Bytes(), unseenRetryPayload)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != unseenRetryCollabBefore+int64(len(unseenRetryPayload)) || arch != unseenRetryArchiveBefore+unseenRetryObj.Reference.CompressedSize {
		t.Fatalf("charges while retried attachment live = (%d, %d); want (%d, %d)", collab, arch, unseenRetryCollabBefore+int64(len(unseenRetryPayload)), unseenRetryArchiveBefore+unseenRetryObj.Reference.CompressedSize)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, unseenRetryUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after deleting retried attachment = %d, %v; want 1", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed sweep after deleting retried attachment = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), unseenRetryObj.Reference); err == nil {
		t.Fatal("retried attachment blob remained readable after reclaim")
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, unseenRetryObj.ID, unseenRetryObj.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("refs after retried attachment reclaim = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != unseenRetryCollabBefore || arch != unseenRetryArchiveBefore {
		t.Fatalf("charges after retried attachment reclaim = (%d, %d); want (%d, %d)", collab, arch, unseenRetryCollabBefore, unseenRetryArchiveBefore)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != otherTenantCollabBefore || arch != otherTenantArchiveBefore {
		t.Fatalf("other tenant charges after retried attachment reclaim = (%d, %d); want (%d, %d)", collab, arch, otherTenantCollabBefore, otherTenantArchiveBefore)
	}

	// Overlapping retries with identical bytes and the same idempotency key: if the second commit pauses across deletion and maintenance of the first attachment, it must not recreate metadata or charge for a reclaimed blob.
	sameKeyCollabBefore, sameKeyArchiveBefore := readCharges(t, fixtures[1].org)
	sameKeyPayload := []byte("overlapping same-key upload payload")
	sameKeyID := hubapi.NewID("idem")
	sameKeyExpected, _, err := attachment.PrepareArchive(string(fixtures[1].org), 1, bytes.NewReader(sameKeyPayload))
	if err != nil {
		t.Fatal(err)
	}
	secondPublished := make(chan struct{})
	resumeSecond := make(chan struct{})
	var secondOnce sync.Once
	objects.setAfterPublish(func(key string) {
		if !strings.HasSuffix(key, "/"+sameKeyExpected.SHA256) {
			return
		}
		secondOnce.Do(func() {
			close(secondPublished)
			<-resumeSecond
		})
	})
	secondRespCh := make(chan *httptest.ResponseRecorder, 1)
	var sameKeyWG sync.WaitGroup
	sameKeyWG.Go(func() {
		secondRespCh <- postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap.txt", "text/plain", sameKeyPayload, sameKeyID)
	})
	t.Cleanup(func() {
		objects.setAfterPublish(nil)
		select {
		case <-resumeSecond:
		default:
			close(resumeSecond)
		}
		sameKeyWG.Wait()
	})
	<-secondPublished
	objects.setAfterPublish(nil)
	firstSameKeyResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap.txt", "text/plain", sameKeyPayload, sameKeyID)
	hubfixture.RequireStatus(t, firstSameKeyResp, http.StatusCreated)
	var firstSameKey conversation.AttachmentUpload
	hubfixture.Decode(t, firstSameKeyResp, &firstSameKey)
	firstSameKeyObj := readContentObject(t, fixtures[1], fixtures[1].id, firstSameKey.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, firstSameKey.URL, h.AdminToken(), nil), http.StatusNoContent)
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after first overlapping upload deletion = %d, %v; want 1", swept, err)
	}
	close(resumeSecond)
	secondSameKeyResp := <-secondRespCh
	if secondSameKeyResp.Code == http.StatusCreated {
		var secondSameKey conversation.AttachmentUpload
		hubfixture.Decode(t, secondSameKeyResp, &secondSameKey)
		secondRead := h.Request(t, http.MethodGet, secondSameKey.URL, h.AdminToken(), nil)
		hubfixture.RequireStatus(t, secondRead, http.StatusOK)
		if !bytes.Equal(secondRead.Body.Bytes(), sameKeyPayload) {
			t.Fatalf("second overlapping upload bytes = %q; want %q", secondRead.Body.Bytes(), sameKeyPayload)
		}
		t.Fatalf("stale second overlapping upload unexpectedly succeeded after blob reclaim")
	}
	hubfixture.RequireStatus(t, secondSameKeyResp, http.StatusConflict)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep after stale overlapping upload settled = %d, %v; want 0", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed sweep after stale overlapping upload settled = %d, %v; want 0", swept, err)
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != sameKeyCollabBefore || arch != sameKeyArchiveBefore {
		t.Fatalf("charges after stale overlapping upload = (%d, %d); want (%d, %d)", collab, arch, sameKeyCollabBefore, sameKeyArchiveBefore)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, firstSameKeyObj.ID, firstSameKeyObj.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("refs after stale overlapping upload = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	freshSameKey := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap.txt", "text/plain", sameKeyPayload)
	freshSameKeyRead := h.Request(t, http.MethodGet, freshSameKey.URL, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, freshSameKeyRead, http.StatusOK)
	if !bytes.Equal(freshSameKeyRead.Body.Bytes(), sameKeyPayload) {
		t.Fatalf("fresh upload after overlap bytes = %q; want %q", freshSameKeyRead.Body.Bytes(), sameKeyPayload)
	}
	if collab, _ := readCharges(t, fixtures[1].org); collab != sameKeyCollabBefore+int64(len(sameKeyPayload)) {
		t.Fatalf("charge after fresh upload = %d; want %d", collab, sameKeyCollabBefore+int64(len(sameKeyPayload)))
	}

	// Overlapping same-key uploads where one pauses after staging and before its object write: each pending write keeps its own staging owner so maintenance does not delete and refund the blob before the pending write settles, and replaying maintenance after settlement removes the physical key and returns both charge counters to baseline.
	beforeWriteCollabBefore, beforeWriteArchiveBefore := readCharges(t, fixtures[1].org)
	beforeWriteOtherCollabBefore, beforeWriteOtherArchiveBefore := readCharges(t, fixtures[0].org)
	beforeWritePayload := []byte("overlapping same-key upload before-write payload")
	beforeWriteID := hubapi.NewID("idem")
	beforeWriteExpected, _, err := attachment.PrepareArchive(string(fixtures[1].org), 1, bytes.NewReader(beforeWritePayload))
	if err != nil {
		t.Fatal(err)
	}
	beforeWritePaused := make(chan struct{})
	resumeBeforeWrite := make(chan struct{})
	var beforeWriteOnce sync.Once
	objects.setBeforeWrite(func(key string, _ []byte) error {
		if !strings.HasSuffix(key, "/"+beforeWriteExpected.SHA256) {
			return nil
		}
		beforeWriteOnce.Do(func() {
			close(beforeWritePaused)
			<-resumeBeforeWrite
		})
		return nil
	})
	pausedWriteRespCh := make(chan *httptest.ResponseRecorder, 1)
	var beforeWriteWG sync.WaitGroup
	beforeWriteWG.Go(func() {
		pausedWriteRespCh <- postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap-before-write.txt", "text/plain", beforeWritePayload, beforeWriteID)
	})
	t.Cleanup(func() {
		objects.setBeforeWrite(nil)
		select {
		case <-resumeBeforeWrite:
		default:
			close(resumeBeforeWrite)
		}
		beforeWriteWG.Wait()
	})
	<-beforeWritePaused
	objects.setBeforeWrite(nil)
	firstBeforeWriteResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap-before-write.txt", "text/plain", beforeWritePayload, beforeWriteID)
	hubfixture.RequireStatus(t, firstBeforeWriteResp, http.StatusCreated)
	var firstBeforeWrite conversation.AttachmentUpload
	hubfixture.Decode(t, firstBeforeWriteResp, &firstBeforeWrite)
	firstBeforeWriteObj := readContentObject(t, fixtures[1], fixtures[1].id, firstBeforeWrite.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, firstBeforeWrite.URL, h.AdminToken(), nil), http.StatusNoContent)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep while overlapping upload paused before object write = %d, %v; want 0", swept, err)
	}
	close(resumeBeforeWrite)
	pausedWriteResp := <-pausedWriteRespCh
	hubfixture.RequireStatus(t, pausedWriteResp, http.StatusConflict)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after paused before-write upload settled = %d, %v; want 1", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed sweep after paused before-write upload settled = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), firstBeforeWriteObj.Reference); err == nil {
		t.Fatal("physical blob remained present after paused before-write upload settled and maintenance replayed")
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != beforeWriteCollabBefore || arch != beforeWriteArchiveBefore {
		t.Fatalf("charges after paused before-write overlap = (%d, %d); want (%d, %d)", collab, arch, beforeWriteCollabBefore, beforeWriteArchiveBefore)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, firstBeforeWriteObj.ID, firstBeforeWriteObj.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("refs after paused before-write overlap = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != beforeWriteOtherCollabBefore || arch != beforeWriteOtherArchiveBefore {
		t.Fatalf("other tenant charges after paused before-write overlap = (%d, %d); want (%d, %d)", collab, arch, beforeWriteOtherCollabBefore, beforeWriteOtherArchiveBefore)
	}

	// Overlapping same-key upload paused before object write across AttachmentReclaimLease expiry: maintenance removes the expired staging owner, deletes the blob and refunds charges, then resuming the paused upload re-writes the blob before failing with 409 Conflict; cleanup re-registers an expired staging owner so replayed maintenance removes the late-written blob and returns charges to baseline.
	expiredWriteCollabBefore, expiredWriteArchiveBefore := readCharges(t, fixtures[1].org)
	expiredWriteOtherCollabBefore, expiredWriteOtherArchiveBefore := readCharges(t, fixtures[0].org)
	expiredWritePayload := []byte("overlapping same-key upload paused past reclaim lease payload")
	expiredWriteID := hubapi.NewID("idem")
	expiredWriteExpected, _, err := attachment.PrepareArchive(string(fixtures[1].org), 1, bytes.NewReader(expiredWritePayload))
	if err != nil {
		t.Fatal(err)
	}
	expiredWritePaused := make(chan struct{})
	resumeExpiredWrite := make(chan struct{})
	var expiredWriteOnce sync.Once
	objects.setBeforeWrite(func(key string, _ []byte) error {
		if !strings.HasSuffix(key, "/"+expiredWriteExpected.SHA256) {
			return nil
		}
		expiredWriteOnce.Do(func() {
			close(expiredWritePaused)
			<-resumeExpiredWrite
		})
		return nil
	})
	expiredWriteRespCh := make(chan *httptest.ResponseRecorder, 1)
	var expiredWriteWG sync.WaitGroup
	expiredWriteWG.Go(func() {
		expiredWriteRespCh <- postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap-expired-write.txt", "text/plain", expiredWritePayload, expiredWriteID)
	})
	t.Cleanup(func() {
		objects.setBeforeWrite(nil)
		select {
		case <-resumeExpiredWrite:
		default:
			close(resumeExpiredWrite)
		}
		expiredWriteWG.Wait()
	})
	<-expiredWritePaused
	objects.setBeforeWrite(nil)
	firstExpiredWriteResp := postConversationAttachment(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].id, "overlap-expired-write.txt", "text/plain", expiredWritePayload, expiredWriteID)
	hubfixture.RequireStatus(t, firstExpiredWriteResp, http.StatusCreated)
	var firstExpiredWrite conversation.AttachmentUpload
	hubfixture.Decode(t, firstExpiredWriteResp, &firstExpiredWrite)
	firstExpiredWriteObj := readContentObject(t, fixtures[1], fixtures[1].id, firstExpiredWrite.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, firstExpiredWrite.URL, h.AdminToken(), nil), http.StatusNoContent)
	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("sweep after reclaim lease expiry while upload paused = %d, %v; want 1", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), firstExpiredWriteObj.Reference); err == nil {
		t.Fatal("physical blob remained present after lease-expired sweep")
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != expiredWriteCollabBefore || arch != expiredWriteArchiveBefore {
		t.Fatalf("charges after lease-expired sweep = (%d, %d); want (%d, %d)", collab, arch, expiredWriteCollabBefore, expiredWriteArchiveBefore)
	}
	close(resumeExpiredWrite)
	expiredWriteResp := <-expiredWriteRespCh
	hubfixture.RequireStatus(t, expiredWriteResp, http.StatusConflict)
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("sweep after paused upload resumed past lease expiry = %d, %v; want 0", swept, err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("replayed sweep after paused upload resumed past lease expiry = %d, %v; want 0", swept, err)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), firstExpiredWriteObj.Reference); err == nil {
		t.Fatal("physical blob remained present after paused upload resumed past lease expiry and maintenance replayed")
	}
	if collab, arch := readCharges(t, fixtures[1].org); collab != expiredWriteCollabBefore || arch != expiredWriteArchiveBefore {
		t.Fatalf("charges after paused upload resumed past lease expiry = (%d, %d); want (%d, %d)", collab, arch, expiredWriteCollabBefore, expiredWriteArchiveBefore)
	}
	if att, own, cnt, arc := countRefs(t, fixtures[1].org, firstExpiredWriteObj.ID, firstExpiredWriteObj.ArchiveID); att != 0 || own != 0 || cnt != 0 || arc != 0 {
		t.Fatalf("refs after paused upload resumed past lease expiry = (%d,%d,%d,%d); want (0,0,0,0)", att, own, cnt, arc)
	}
	if collab, arch := readCharges(t, fixtures[0].org); collab != expiredWriteOtherCollabBefore || arch != expiredWriteOtherArchiveBefore {
		t.Fatalf("other tenant charges after paused upload resumed past lease expiry = (%d, %d); want (%d, %d)", collab, arch, expiredWriteOtherCollabBefore, expiredWriteOtherArchiveBefore)
	}

	// Expired conversation-publication owners on a deleted attachment drain within the bounded per-tick sweep batch instead of deleting all owners inline during reclaim planning.
	boundedCollabBefore, _ := readCharges(t, fixtures[1].org)
	boundedPayload := []byte("bounded publication owner drain payload")
	boundedUpload := uploadConversationAttachmentHTTP(t, h.Handler(), fixtures[1].base, h.AdminToken(), fixtures[1].other, "bounded-pub.txt", "text/plain", boundedPayload)
	boundedObj := readContentObject(t, fixtures[1], fixtures[1].other, boundedUpload.ID)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, boundedUpload.URL, h.AdminToken(), nil), http.StatusNoContent)
	expiredAt := clock().Add(-conversationstore.AttachmentReclaimLease - time.Second)
	if _, err := admin.ExecContext(t.Context(), `
		INSERT INTO archive_object_owners(organization_id,archive_id,owner_kind,owner_id,created_at)
		SELECT $1,$2,'conversation-publication','expired_pub_'||g::text,$3::timestamptz - (g * interval '1 microsecond')
		FROM generate_series(1,201) AS g`,
		fixtures[1].org, boundedObj.ArchiveID, expiredAt); err != nil {
		t.Fatal(err)
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 0 {
		t.Fatalf("first bounded sweep with 201 expired publication owners = %d, %v; want 0", swept, err)
	}
	var remainingPubOwners int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind='conversation-publication'`, fixtures[1].org, boundedObj.ArchiveID).Scan(&remainingPubOwners); err != nil {
		t.Fatal(err)
	}
	if remainingPubOwners != 1 {
		t.Fatalf("remaining expired publication owners after first bounded tick = %d; want 1", remainingPubOwners)
	}
	if stored, err := objects.ReadContent(t.Context(), string(fixtures[1].org), boundedObj.Reference); err != nil || !bytes.Equal(stored, boundedPayload) {
		t.Fatalf("blob deleted before remaining publication owner drained: %q, %v", stored, err)
	}
	if collab, _ := readCharges(t, fixtures[1].org); collab != boundedCollabBefore+int64(len(boundedPayload)) {
		t.Fatalf("charge refunded before remaining publication owner drained = %d; want %d", collab, boundedCollabBefore+int64(len(boundedPayload)))
	}
	if swept, err := sweeper1.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("second bounded sweep draining final publication owner = %d, %v; want 1", swept, err)
	}
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind='conversation-publication'`, fixtures[1].org, boundedObj.ArchiveID).Scan(&remainingPubOwners); err != nil {
		t.Fatal(err)
	}
	if remainingPubOwners != 0 {
		t.Fatalf("remaining expired publication owners after second bounded tick = %d; want 0", remainingPubOwners)
	}
	if _, err := objects.ReadContent(t.Context(), string(fixtures[1].org), boundedObj.Reference); err == nil {
		t.Fatal("blob remained readable after second bounded tick reclaim")
	}
	if collab, _ := readCharges(t, fixtures[1].org); collab != boundedCollabBefore {
		t.Fatalf("charge after second bounded tick reclaim = %d; want %d", collab, boundedCollabBefore)
	}
}

type plainOnlyContents struct {
	base *conversationContentFixture
}

func (p plainOnlyContents) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	return p.base.PublishContent(ctx, organization, content)
}

func (p plainOnlyContents) ReadContent(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	return p.base.ReadContent(ctx, organization, ref)
}

func (p plainOnlyContents) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	return p.base.DeleteContent(ctx, organization, ref)
}

type delayedDeleteContents struct {
	base    *conversationContentFixture
	started chan struct{}
	resume  chan struct{}
	done    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

func (d *delayedDeleteContents) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	return d.base.PublishContent(ctx, organization, content)
}

func (d *delayedDeleteContents) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	return d.base.PublishContentReference(ctx, organization, ref, content)
}

func (d *delayedDeleteContents) ReadContent(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	return d.base.ReadContent(ctx, organization, ref)
}

func (d *delayedDeleteContents) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return err
	}
	d.once.Do(func() {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer close(d.done)
			close(d.started)
			<-d.resume
			_ = d.base.DeleteContent(context.Background(), organization, ref)
		}()
	})
	select {
	case <-d.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *delayedDeleteContents) wait() {
	d.wg.Wait()
}

type afterWriteProbe struct {
	tenantstore.Repository
	mu         sync.Mutex
	writes     int
	afterWrite func(int)
}

func (r *afterWriteProbe) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	err := r.Repository.WriteTenant(ctx, org, workload, write)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.writes++
	n := r.writes
	fn := r.afterWrite
	r.mu.Unlock()
	if fn != nil {
		fn(n)
	}
	return nil
}

func (r *afterWriteProbe) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, org, workload, read)
}

type countedWriteProbe struct {
	tenantstore.Repository
	mu      sync.Mutex
	writes  int
	onWrite func(int) error
}

func (r *countedWriteProbe) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	r.mu.Lock()
	r.writes++
	n := r.writes
	fn := r.onWrite
	r.mu.Unlock()
	if fn != nil {
		if err := fn(n); err != nil {
			return err
		}
	}
	return r.Repository.WriteTenant(ctx, org, workload, write)
}

func (r *countedWriteProbe) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, org, workload, read)
}

type entryAuthorityArchiveBackend struct {
	mu           sync.Mutex
	objects      map[string][]byte
	delaySHA256  string
	delayOnce    sync.Once
	delayStarted chan struct{}
	delayResume  chan struct{}
	delayDone    chan struct{}
	wg           sync.WaitGroup
}

func (b *entryAuthorityArchiveBackend) PublishContent(_ context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objects == nil {
		b.objects = map[string][]byte{}
	}
	b.objects[ref.Key] = bytes.Clone(compressed)
	return ref, nil
}

func (b *entryAuthorityArchiveBackend) ReadContent(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	b.mu.Lock()
	compressed, ok := b.objects[ref.Key]
	b.mu.Unlock()
	if !ok {
		return nil, artifact.ErrMissing
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	reader.Multistream(false)
	raw, err := io.ReadAll(io.LimitReader(reader, ref.UncompressedSize+1))
	if closeErr := reader.Close(); err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	return raw, nil
}

func (b *entryAuthorityArchiveBackend) handleContent(ctx context.Context, request entryauthority.ContentRequest) ([]byte, error) {
	if request.Delete {
		if b.delaySHA256 != "" && request.Reference.SHA256 == b.delaySHA256 {
			delayed := false
			b.delayOnce.Do(func() {
				delayed = true
				b.wg.Add(1)
				go func() {
					defer b.wg.Done()
					defer close(b.delayDone)
					close(b.delayStarted)
					<-b.delayResume
					b.mu.Lock()
					delete(b.objects, request.Reference.Key)
					b.mu.Unlock()
				}()
			})
			if delayed {
				select {
				case <-b.delayDone:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		b.mu.Lock()
		delete(b.objects, request.Reference.Key)
		b.mu.Unlock()
		return nil, nil
	}
	if request.Write {
		b.mu.Lock()
		if b.objects == nil {
			b.objects = map[string][]byte{}
		}
		b.objects[request.Reference.Key] = bytes.Clone(request.Data)
		b.mu.Unlock()
		return nil, nil
	}
	b.mu.Lock()
	data, ok := b.objects[request.Reference.Key]
	b.mu.Unlock()
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

func TestConversationAttachmentPostgresHostedEntryAuthority(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres hubserver integration test in -short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("entryauthority inherited descriptors are Unix-only")
	}
	const orgID = "org_hosted_entry_reclaim"
	delayedPayload := []byte("hosted entry authority delayed delete payload")
	delayedPrepared, _, err := attachment.PrepareArchive(orgID, 1, bytes.NewReader(delayedPayload))
	if err != nil {
		t.Fatal(err)
	}
	backend := &entryAuthorityArchiveBackend{
		delaySHA256:  delayedPrepared.SHA256,
		delayStarted: make(chan struct{}),
		delayResume:  make(chan struct{}),
		delayDone:    make(chan struct{}),
	}
	binding := entryauthority.Binding{Issuer: "entry", Organization: orgID, Generation: 1}
	parent, err := entryauthority.Start(t.Context(), binding, 5*time.Second, entryauthority.DefaultTenantRequestBudget, nil, entryauthority.Archives{
		Contents: backend,
		Content:  backend.handleContent,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-backend.delayResume:
		default:
			close(backend.delayResume)
		}
		backend.wg.Wait()
		_ = parent.Close()
	})
	childRead, parentWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	parentRead, childWrite, err := os.Pipe()
	if err != nil {
		_ = childRead.Close()
		_ = parentWrite.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = childRead.Close()
		_ = parentWrite.Close()
		_ = parentRead.Close()
		_ = childWrite.Close()
	})
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.timeout=90s", "-test.run=^TestConversationAttachmentPostgresHostedEntryAuthorityHelper$")
	cmd.ExtraFiles = []*os.File{parent.Files[0], parent.Files[1], childRead, childWrite}
	cmd.Env = append(os.Environ(),
		entryauthority.BootstrapEnvironment+"="+entryauthority.BootstrapVersion,
		"DETENT_TEST_HOSTED_ENTRY_HELPER=1",
		"GOCOVERDIR="+t.TempDir(),
	)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("start hosted entry helper: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	_ = childRead.Close()
	_ = childWrite.Close()

	relayStop := make(chan struct{})
	var relayWG sync.WaitGroup
	relayWG.Go(func() {
		select {
		case <-backend.delayStarted:
		case <-relayStop:
			return
		}
		_, _ = fmt.Fprintln(parentWrite, "delete_started")
		reader := bufio.NewReader(parentRead)
		line, err := reader.ReadString('\n')
		if err == nil && strings.TrimSpace(line) == "release_delete" {
			close(backend.delayResume)
			select {
			case <-backend.delayDone:
			case <-relayStop:
				return
			}
			_, _ = fmt.Fprintln(parentWrite, "delete_done")
		}
	})
	t.Cleanup(func() {
		close(relayStop)
		select {
		case <-backend.delayResume:
		default:
			close(backend.delayResume)
		}
		_ = parentRead.Close()
		_ = parentWrite.Close()
		relayWG.Wait()
	})

	if err := cmd.Wait(); err != nil {
		t.Fatalf("hosted entry helper failed: %v\n%s", err, output.String())
	}
}

func TestConversationAttachmentPostgresHostedEntryAuthorityHelper(t *testing.T) {
	if os.Getenv("DETENT_TEST_HOSTED_ENTRY_HELPER") == "" {
		return
	}
	const orgID = "org_hosted_entry_reclaim"
	binding := entryauthority.Binding{Issuer: "entry", Organization: orgID, Generation: 1}
	authority, err := entryauthority.Open(t.Context(), os.Getenv(entryauthority.BootstrapEnvironment), binding, 5*time.Second)
	if err != nil {
		t.Fatalf("open entryauthority client: %v", err)
	}
	t.Cleanup(func() { _ = authority.Close() })
	ctrlRead := os.NewFile(5, "hosted-entry-ctrl-read")
	ctrlWrite := os.NewFile(6, "hosted-entry-ctrl-write")
	t.Cleanup(func() {
		_ = ctrlRead.Close()
		_ = ctrlWrite.Close()
	})
	ctrlReader := bufio.NewReader(ctrlRead)

	var clockMu sync.Mutex
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	cfg := hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider())
	cfg.Clock = clock
	cfg.Hosted.OrganizationID = orgID
	cfg.Conversation = &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: authority}
	hosted := hubfixture.OpenHosted(t, cfg)
	project := hosted.SeedProject(t, "prj_hosted_entry", "Example")
	base := hubfixture.ProjectBase(orgID, project.ID)
	owner := hosted.User(t, "entry-owner", "owner", "owner@example.test", "", "")
	hosted.Grant(t, owner, project.ID, true, false)

	createResp := hosted.Request(t, owner, http.MethodPost, base+"/conversations", conversations.ConversationCreateRequest{Key: hubapi.NewID("create"), Title: "Example"})
	hubfixture.RequireStatus(t, createResp, http.StatusCreated)
	var createdResp conversations.ConversationCreatedResponse
	hubfixture.Decode(t, createResp, &createdResp)
	convID := createdResp.Conversation.ID

	// Upload matching an existing execution-scoped archive through the hosted entry-authority client succeeds and is downloadable.
	scopedPayload := []byte("hosted entry authority existing scoped archive payload")
	firstResp := postHostedConversationAttachment(t, hosted, owner, base, convID, "scoped-1.txt", "text/plain", scopedPayload, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, firstResp, http.StatusCreated)
	var firstUpload conversation.AttachmentUpload
	hubfixture.Decode(t, firstResp, &firstUpload)
	var firstObj conversationstore.ContentObject
	if err := hosted.Repository.ReadTenant(t.Context(), orgID, corestore.Serving, func(r tenantstore.Reader) error {
		a, err := r.(conversationstore.AttachmentReader).ConversationAttachment(t.Context(), project.ID, convID, firstUpload.ID)
		if err != nil {
			return err
		}
		firstObj, err = r.ConversationContent(t.Context(), a.ContentID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !firstObj.Reference.ExecutionScoped(orgID) {
		t.Fatalf("first hosted upload key %q is not execution-scoped", firstObj.Reference.Key)
	}
	secondResp := postHostedConversationAttachment(t, hosted, owner, base, convID, "scoped-2.txt", "text/plain", scopedPayload, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, secondResp, http.StatusCreated)
	var secondUpload conversation.AttachmentUpload
	hubfixture.Decode(t, secondResp, &secondUpload)
	secondDownload := hosted.Request(t, owner, http.MethodGet, secondUpload.URL, nil)
	hubfixture.RequireStatus(t, secondDownload, http.StatusOK)
	if !bytes.Equal(secondDownload.Body.Bytes(), scopedPayload) {
		t.Fatalf("hosted matching scoped upload bytes = %q; want %q", secondDownload.Body.Bytes(), scopedPayload)
	}

	// Delayed delete across lease expiry on the hosted entry-authority client preserves replacement bytes after the old delete completes.
	var collabBefore int64
	if err := hosted.Repository.ReadTenant(t.Context(), orgID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		collabBefore, err = r.CollaborationBytes(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	delayedPayload := []byte("hosted entry authority delayed delete payload")
	origResp := postHostedConversationAttachment(t, hosted, owner, base, convID, "delayed.txt", "text/plain", delayedPayload, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, origResp, http.StatusCreated)
	var origUpload conversation.AttachmentUpload
	hubfixture.Decode(t, origResp, &origUpload)
	hubfixture.RequireStatus(t, hosted.Request(t, owner, http.MethodDelete, origUpload.URL, nil), http.StatusNoContent)

	sweeper := newConversationSweeperWithContents(hosted.Repository, orgID, clock, authority)
	sweepCtx, cancelSweep := context.WithCancel(t.Context())
	sweepDone := make(chan error, 1)
	var sweepWG sync.WaitGroup
	sweepWG.Go(func() {
		_, err := sweeper.SweepAttachments(sweepCtx)
		sweepDone <- err
	})
	t.Cleanup(func() {
		cancelSweep()
		sweepWG.Wait()
	})
	line, err := ctrlReader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "delete_started" {
		t.Fatalf("read delete_started = %q, %v", line, err)
	}
	cancelSweep()
	if err := <-sweepDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled hosted sweep err = %v; want context.Canceled", err)
	}

	advanceClock(conversationstore.AttachmentReclaimLease)
	if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
		t.Fatalf("hosted takeover sweep = %d, %v; want 1", swept, err)
	}
	var collabAfter int64
	if err := hosted.Repository.ReadTenant(t.Context(), orgID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		collabAfter, err = r.CollaborationBytes(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if collabAfter != collabBefore {
		t.Fatalf("hosted charge after reclaim = %d; want %d", collabAfter, collabBefore)
	}

	replResp := postHostedConversationAttachment(t, hosted, owner, base, convID, "delayed.txt", "text/plain", delayedPayload, hubapi.NewID("idem"))
	hubfixture.RequireStatus(t, replResp, http.StatusCreated)
	var replUpload conversation.AttachmentUpload
	hubfixture.Decode(t, replResp, &replUpload)
	if _, err := fmt.Fprintln(ctrlWrite, "release_delete"); err != nil {
		t.Fatal(err)
	}
	line, err = ctrlReader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "delete_done" {
		t.Fatalf("read delete_done = %q, %v", line, err)
	}
	replDownload := hosted.Request(t, owner, http.MethodGet, replUpload.URL, nil)
	hubfixture.RequireStatus(t, replDownload, http.StatusOK)
	if !bytes.Equal(replDownload.Body.Bytes(), delayedPayload) {
		t.Fatalf("hosted replacement attachment bytes = %q; want %q", replDownload.Body.Bytes(), delayedPayload)
	}
}

type sharedRunEventArchiveStore struct {
	conversationContentFixture
	pauseMu      sync.Mutex
	pauseKey     string
	storeDone    chan struct{}
	resume       chan struct{}
	pausedOnce   bool
	pauseReadKey string
	readDone     chan struct{}
	readResume   chan struct{}
	readPaused   bool
}

func (s *sharedRunEventArchiveStore) armPause(key string) (<-chan struct{}, func()) {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	done := make(chan struct{})
	resume := make(chan struct{})
	s.pauseKey = key
	s.storeDone = done
	s.resume = resume
	s.pausedOnce = false
	var once sync.Once
	return done, func() {
		once.Do(func() { close(resume) })
	}
}

func (s *sharedRunEventArchiveStore) armReadPause(key string) (<-chan struct{}, func()) {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	done := make(chan struct{})
	resume := make(chan struct{})
	s.pauseReadKey = key
	s.readDone = done
	s.readResume = resume
	s.readPaused = false
	var once sync.Once
	return done, func() {
		once.Do(func() { close(resume) })
	}
}

func (s *sharedRunEventArchiveStore) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if err := s.conversationContentFixture.PublishContentReference(ctx, organization, ref, content); err != nil {
		return err
	}
	s.pauseMu.Lock()
	shouldPause := !s.pausedOnce && s.pauseKey != "" && (s.pauseKey == ref.Key || strings.HasSuffix(ref.Key, "/"+s.pauseKey))
	var done, resume chan struct{}
	if shouldPause {
		s.pausedOnce = true
		done, resume = s.storeDone, s.resume
	}
	s.pauseMu.Unlock()
	if shouldPause {
		close(done)
		select {
		case <-resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *sharedRunEventArchiveStore) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	ref, err := s.PublishContent(ctx, organization, raw)
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	s.pauseMu.Lock()
	shouldPause := !s.pausedOnce && s.pauseKey != "" && s.pauseKey == ref.Key
	var done, resume chan struct{}
	if shouldPause {
		s.pausedOnce = true
		done, resume = s.storeDone, s.resume
	}
	s.pauseMu.Unlock()
	if shouldPause {
		close(done)
		select {
		case <-resume:
		case <-ctx.Done():
			return attachment.ArchiveReference{}, ctx.Err()
		}
	}
	return ref, nil
}

func (s *sharedRunEventArchiveStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	data, err := s.ReadContent(ctx, organization, ref)
	if err != nil {
		return nil, err
	}
	s.pauseMu.Lock()
	shouldPause := !s.readPaused && s.pauseReadKey != "" && (s.pauseReadKey == ref.Key || strings.HasSuffix(ref.Key, "/"+s.pauseReadKey))
	var done, resume chan struct{}
	if shouldPause {
		s.readPaused = true
		done, resume = s.readDone, s.readResume
	}
	s.pauseMu.Unlock()
	if shouldPause {
		close(done)
		select {
		case <-resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return data, nil
}

func TestConversationAttachmentPostgresReclaimRunnerEventOverlap(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	var sweepClockMu sync.Mutex
	sweepNow := now
	sweepClock := func() time.Time {
		sweepClockMu.Lock()
		defer sweepClockMu.Unlock()
		return sweepNow
	}
	advanceSweepClock := func(d time.Duration) {
		sweepClockMu.Lock()
		sweepNow = sweepNow.Add(d)
		sweepClockMu.Unlock()
	}
	shared := &sharedRunEventArchiveStore{}
	h := hubfixture.Open(t, hubfixture.Config{
		Clock:        clock,
		RunDetails:   shared,
		Conversation: &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 100, ArchiveContents: shared},
	})
	repository, admin := h.Repository, h.Admin

	for i, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			native := hubfixture.NewNative(t, h, org, fmt.Sprintf("run-overlap-%d", i))
			runner := hubfixture.PrepareRunner(t, native, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			runner.Redemption.BackendIsolation["codex"] = runner.Redemption.BackendIsolation["test"]
			runner.Enroll(t)
			capReport := hubfixture.CapacityReport(now)
			capReport.MaxConcurrent = 2
			hubfixture.PublishCapacity(t, native, runner, capReport)
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT(organization_id,name) DO UPDATE SET value=0`, org); err != nil {
				t.Fatal(err)
			}
			claimAttempt := func(t *testing.T, label string) (tracker.NativeLease, tracker.NativeRunData, string) {
				t.Helper()
				createResp := h.Request(t, http.MethodPost, native.Base+"/work-items", native.Token, tracker.CreateIssue{
					Mutation: tracker.Mutation{IdempotencyKey: "issue_" + label},
					Title:    "Overlap " + label,
					Body:     hubfixture.IssueBody(),
					State:    "Todo",
				})
				hubfixture.RequireStatus(t, createResp, http.StatusOK)
				var issue tracker.NativeIssue
				hubfixture.Decode(t, createResp, &issue)

				claimResp := h.Request(t, http.MethodPost, native.Base+"/claims", runner.Redemption.Credential, hubfixture.ProviderClaim(runner, issue, "sess_"+label))
				hubfixture.RequireStatus(t, claimResp, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, claimResp, &lease)

				data := tracker.NativeRunData{
					AttemptID:    hubapi.NewID("attempt"),
					RunID:        hubapi.NewID("run"),
					LeaseID:      lease.ID,
					FencingToken: lease.FencingToken,
					PolicyID:     lease.PolicyID,
					MachineID:    lease.MachineID,
					SessionID:    lease.SessionID,
					RunnerID:     runner.Binding.RunnerID,
					Sequence:     1,
					Identity:     &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"},
				}
				eventPath := native.Base + "/work-items/" + string(lease.WorkItemID) + "/events"
				hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, eventPath, runner.Redemption.Credential, tracker.NativeRunEvent{
					Mutation:      tracker.Mutation{IdempotencyKey: "start_" + data.AttemptID},
					Type:          "run.started",
					SchemaVersion: 1,
					Data:          data,
				}), http.StatusOK)
				return lease, data, eventPath
			}
			leaseA, dataA, eventPathA := claimAttempt(t, fmt.Sprintf("a_%d", i))
			_, dataB, eventPathB := claimAttempt(t, fmt.Sprintf("b_%d", i))

			convID := conversation.NewConversationID()
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
					OrganizationID: org, ProjectID: native.Project.ID, ID: convID,
					OwnerPrincipalID: hubfixture.AdminCredentialID, Origin: conversations.ConversationOriginUser,
					Title: "Example", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive,
					Revision: 1, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now},
					Preferences: conversation.DefaultPreferences(), CreatedAt: now, UpdatedAt: now,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}

			seedDeletedLegacyAttachment := func(t *testing.T, payload []byte) (string, attachment.ArchiveReference) {
				t.Helper()
				ref, err := shared.PublishContent(t.Context(), string(org), payload)
				if err != nil {
					t.Fatal(err)
				}
				if ref.ExecutionScoped(string(org)) {
					t.Fatalf("legacy fixture key %q unexpectedly scoped", ref.Key)
				}
				at := clock().UTC().Truncate(time.Microsecond)
				expires := at.Add(conversation.AttachmentTTL)
				attID := conversation.NewAttachmentID()
				contentID := conversations.ContentArchiveID(string(org), ref)
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.LockArchiveAccounting(t.Context()); err != nil {
						return err
					}
					if _, err := w.AdjustCollaborationBytes(t.Context(), int64(len(payload)), 1<<30); err != nil {
						return err
					}
					return w.(conversationstore.AttachmentWriter).CreateConversationAttachment(t.Context(), conversationstore.Attachment{
						OrganizationID: org, ProjectID: native.Project.ID, ConversationID: convID,
						ID: attID, PrincipalID: hubfixture.AdminCredentialID, Name: "legacy-event.json",
						MIME: "application/json", Size: int64(len(payload)), ArtifactRef: hubapi.NewID("legacyrun"),
						ContentID: contentID, CreatedAt: at, ExpiresAt: &expires,
					}, conversationstore.ContentObject{
						OrganizationID: org, ID: contentID, ArchiveID: contentID, Reference: ref, CreatedAt: at,
					})
				}); err != nil {
					t.Fatal(err)
				}
				delPath := fmt.Sprintf("%s/conversations/%s/attachments/%s", native.Base, convID, attID)
				hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, delPath, h.AdminToken(), nil), http.StatusNoContent)
				return attID, ref
			}

			sweeper := newConversationSweeperWithContents(repository, org, sweepClock, shared)

			dataA.Sequence = 2
			dataA.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", LocalAttemptID: 1, HeartbeatAt: now}
			payloadA, err := json.Marshal(dataA)
			if err != nil {
				t.Fatal(err)
			}
			_, refA := seedDeletedLegacyAttachment(t, payloadA)

			storeDone, releasePause := shared.armPause(refA.SHA256)
			eventA := tracker.NativeRunEvent{
				Mutation:      tracker.Mutation{IdempotencyKey: "overlap_" + dataA.AttemptID},
				Type:          "run.observed",
				SchemaVersion: 1,
				Data:          dataA,
			}
			respCh := make(chan *httptest.ResponseRecorder, 1)
			var wg sync.WaitGroup
			wg.Go(func() {
				respCh <- h.Request(t, http.MethodPost, eventPathA, runner.Redemption.Credential, eventA)
			})
			t.Cleanup(func() {
				releasePause()
				wg.Wait()
			})

			select {
			case <-storeDone:
			case resp := <-respCh:
				t.Fatalf("runner event finished before pause barrier: status=%d body=%s", resp.Code, resp.Body.String())
			}

			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("sweep during prepared scoped runner event = %d, %v; want 1", swept, err)
			}
			if _, err := shared.ReadDetail(t.Context(), string(org), refA); err == nil {
				t.Fatalf("reclaimed legacy blob %s remained readable", refA.Key)
			}

			releasePause()
			respA := <-respCh
			hubfixture.RequireStatus(t, respA, http.StatusOK)

			var committedRefA attachment.ArchiveReference
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				attempt, err := r.Attempt(t.Context(), dataA.AttemptID)
				if err != nil {
					return err
				}
				object, err := r.(interface {
					ArchiveObjectByKey(context.Context, string) (artifactstore.ArchiveObject, error)
				}).ArchiveObjectByKey(t.Context(), attempt.PayloadObjectKey)
				if err != nil {
					return err
				}
				committedRefA = object.Reference
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !committedRefA.ExecutionScoped(string(org)) || committedRefA.Key == refA.Key {
				t.Fatalf("committed attempt payload_object_key = %q; want scoped key distinct from %q", committedRefA.Key, refA.Key)
			}
			gotA, err := shared.ReadDetail(t.Context(), string(org), committedRefA)
			if err != nil || !bytes.Equal(gotA, payloadA) {
				t.Fatalf("committed event bytes through stored reference = %q, %v; want %q", gotA, err, payloadA)
			}
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("post-commit sweep = %d, %v; want 0", swept, err)
			}
			if got, err := shared.ReadDetail(t.Context(), string(org), committedRefA); err != nil || !bytes.Equal(got, payloadA) {
				t.Fatalf("committed event bytes after post-commit sweep = %q, %v; want %q", got, err, payloadA)
			}

			// Hold a delayed legacy attachment delete through lease expiry, takeover finalization, and runner-event commit; releasing it afterwards must not delete the committed runner event's bytes.
			dataB.Sequence = 2
			dataB.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", LocalAttemptID: 1, HeartbeatAt: now}
			payloadB, err := json.Marshal(dataB)
			if err != nil {
				t.Fatal(err)
			}
			_, refB := seedDeletedLegacyAttachment(t, payloadB)

			runDeleteStarted := make(chan struct{})
			runResumeDelete := make(chan struct{})
			runDeliveryDone := make(chan struct{})
			delayedShared := &delayedDeleteContents{
				base:    &shared.conversationContentFixture,
				started: runDeleteStarted,
				resume:  runResumeDelete,
				done:    runDeliveryDone,
			}
			delayedSweeper := newConversationSweeperWithContents(repository, org, sweepClock, delayedShared)
			runSweepCtx, cancelRunSweep := context.WithCancel(t.Context())
			runSweepDone := make(chan error, 1)
			var runSweepWG sync.WaitGroup
			runSweepWG.Go(func() {
				_, err := delayedSweeper.SweepAttachments(runSweepCtx)
				runSweepDone <- err
			})
			t.Cleanup(func() {
				cancelRunSweep()
				select {
				case <-runResumeDelete:
				default:
					close(runResumeDelete)
				}
				runSweepWG.Wait()
				delayedShared.wait()
			})
			select {
			case <-runDeleteStarted:
			case err := <-runSweepDone:
				t.Fatalf("delayed sweep exited before starting delete: %v", err)
			}
			cancelRunSweep()
			if err := <-runSweepDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled delayed sweep err = %v; want context.Canceled", err)
			}

			advanceSweepClock(conversationstore.AttachmentReclaimLease)
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("takeover sweep after delayed legacy delete = %d, %v; want 1", swept, err)
			}
			if _, err := shared.ReadDetail(t.Context(), string(org), refB); err == nil {
				t.Fatalf("reclaimed legacy blob %s remained readable before runner event commit", refB.Key)
			}

			eventB := tracker.NativeRunEvent{
				Mutation:      tracker.Mutation{IdempotencyKey: "delayed_delete_" + dataB.AttemptID},
				Type:          "run.observed",
				SchemaVersion: 1,
				Data:          dataB,
			}
			respAfterTakeover := h.Request(t, http.MethodPost, eventPathB, runner.Redemption.Credential, eventB)
			hubfixture.RequireStatus(t, respAfterTakeover, http.StatusOK)

			var committedRefB attachment.ArchiveReference
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				attempt, err := r.Attempt(t.Context(), dataB.AttemptID)
				if err != nil {
					return err
				}
				object, err := r.(interface {
					ArchiveObjectByKey(context.Context, string) (artifactstore.ArchiveObject, error)
				}).ArchiveObjectByKey(t.Context(), attempt.PayloadObjectKey)
				if err != nil {
					return err
				}
				committedRefB = object.Reference
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !committedRefB.ExecutionScoped(string(org)) || committedRefB.Key == refB.Key {
				t.Fatalf("committed attempt payload_object_key = %q; want scoped key distinct from %q", committedRefB.Key, refB.Key)
			}
			close(runResumeDelete)
			<-runDeliveryDone

			gotB, err := shared.ReadDetail(t.Context(), string(org), committedRefB)
			if err != nil || !bytes.Equal(gotB, payloadB) {
				t.Fatalf("committed event bytes after delayed legacy delete = %q, %v; want %q", gotB, err, payloadB)
			}

			diffPath := native.Base + "/attempts/" + dataA.AttemptID + "/diff"
			diffFilesA := []tracker.AttemptDiffFile{{Path: fmt.Sprintf("overlap_%d_a.go", i), Status: tracker.DiffStatusModified, Additions: 1, Patch: "+overlap-a"}}
			normalizedA, _ := tracker.NormalizeDiffFiles(diffFilesA)
			diffPayloadA, err := json.Marshal(normalizedA)
			if err != nil {
				t.Fatal(err)
			}
			_, diffRefA := seedDeletedLegacyAttachment(t, diffPayloadA)

			readDone, releaseReadPause := shared.armReadPause(diffRefA.SHA256)
			diffReqA := tracker.AttemptDiffRequest{
				Producer:   tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: dataA.AttemptID, RunnerID: dataA.RunnerID, LeaseID: dataA.LeaseID, FencingToken: dataA.FencingToken},
				Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1},
				BaseSHA:    strings.Repeat("a", 40),
				HeadSHA:    strings.Repeat("b", 40),
				Files:      diffFilesA,
			}
			diffRespCh := make(chan *httptest.ResponseRecorder, 1)
			var diffWG sync.WaitGroup
			diffWG.Go(func() {
				diffRespCh <- h.Request(t, http.MethodPost, diffPath, runner.Redemption.Credential, diffReqA)
			})
			t.Cleanup(func() {
				releaseReadPause()
				diffWG.Wait()
			})

			select {
			case <-readDone:
			case resp := <-diffRespCh:
				t.Fatalf("attempt diff finished before read pause barrier: status=%d body=%s", resp.Code, resp.Body.String())
			}

			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("sweep during verified scoped attempt diff = %d, %v; want 1", swept, err)
			}

			releaseReadPause()
			diffRespA := <-diffRespCh
			hubfixture.RequireStatus(t, diffRespA, http.StatusAccepted)
			var diffReceiptA tracker.AttemptDiffReceipt
			hubfixture.Decode(t, diffRespA, &diffReceiptA)
			if !diffReceiptA.Accepted || diffReceiptA.FileCount != 1 {
				t.Fatalf("attempt diff receipt = %+v; want accepted with 1 file", diffReceiptA)
			}
			diffReadA := h.Request(t, http.MethodGet, diffPath, runner.Redemption.Credential, nil)
			hubfixture.RequireStatus(t, diffReadA, http.StatusOK)
			var storedDiffA tracker.AttemptDiff
			hubfixture.Decode(t, diffReadA, &storedDiffA)
			if storedDiffA.ID != diffReceiptA.DiffID || len(storedDiffA.Files) != 1 || storedDiffA.Files[0].Patch != "+overlap-a" {
				t.Fatalf("committed attempt diff read = %+v; want diff %s with +overlap-a", storedDiffA, diffReceiptA.DiffID)
			}
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("post-diff-commit sweep = %d, %v; want 0", swept, err)
			}
			diffReadAfterSweep := h.Request(t, http.MethodGet, diffPath, runner.Redemption.Credential, nil)
			hubfixture.RequireStatus(t, diffReadAfterSweep, http.StatusOK)

			diffFilesB := []tracker.AttemptDiffFile{{Path: fmt.Sprintf("overlap_%d_b.go", i), Status: tracker.DiffStatusModified, Additions: 2, Patch: "+overlap-b"}}
			normalizedB, _ := tracker.NormalizeDiffFiles(diffFilesB)
			diffPayloadB, err := json.Marshal(normalizedB)
			if err != nil {
				t.Fatal(err)
			}
			_, diffRefB := seedDeletedLegacyAttachment(t, diffPayloadB)

			diffDeleteStarted := make(chan struct{})
			diffResumeDelete := make(chan struct{})
			diffDeliveryDone := make(chan struct{})
			diffDelayedShared := &delayedDeleteContents{
				base:    &shared.conversationContentFixture,
				started: diffDeleteStarted,
				resume:  diffResumeDelete,
				done:    diffDeliveryDone,
			}
			diffDelayedSweeper := newConversationSweeperWithContents(repository, org, sweepClock, diffDelayedShared)
			diffSweepCtx, cancelDiffSweep := context.WithCancel(t.Context())
			diffSweepDone := make(chan error, 1)
			var diffSweepWG sync.WaitGroup
			diffSweepWG.Go(func() {
				_, err := diffDelayedSweeper.SweepAttachments(diffSweepCtx)
				diffSweepDone <- err
			})
			t.Cleanup(func() {
				cancelDiffSweep()
				select {
				case <-diffResumeDelete:
				default:
					close(diffResumeDelete)
				}
				diffSweepWG.Wait()
				diffDelayedShared.wait()
			})
			select {
			case <-diffDeleteStarted:
			case err := <-diffSweepDone:
				t.Fatalf("delayed diff sweep exited before starting delete: %v", err)
			}
			cancelDiffSweep()
			if err := <-diffSweepDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled delayed diff sweep err = %v; want context.Canceled", err)
			}

			advanceSweepClock(conversationstore.AttachmentReclaimLease)
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("takeover sweep after delayed legacy diff delete = %d, %v; want 1", swept, err)
			}
			if _, err := shared.ReadDetail(t.Context(), string(org), diffRefB); err == nil {
				t.Fatalf("reclaimed legacy diff blob %s remained readable before diff commit", diffRefB.Key)
			}

			diffReqB := tracker.AttemptDiffRequest{
				Producer:   tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: dataA.AttemptID, RunnerID: dataA.RunnerID, LeaseID: dataA.LeaseID, FencingToken: dataA.FencingToken},
				Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 2},
				BaseSHA:    strings.Repeat("b", 40),
				HeadSHA:    strings.Repeat("c", 40),
				Files:      diffFilesB,
			}
			diffAfterTakeover := h.Request(t, http.MethodPost, diffPath, runner.Redemption.Credential, diffReqB)
			hubfixture.RequireStatus(t, diffAfterTakeover, http.StatusAccepted)
			var diffReceiptB tracker.AttemptDiffReceipt
			hubfixture.Decode(t, diffAfterTakeover, &diffReceiptB)
			close(diffResumeDelete)
			<-diffDeliveryDone
			diffReadB := h.Request(t, http.MethodGet, diffPath, runner.Redemption.Credential, nil)
			hubfixture.RequireStatus(t, diffReadB, http.StatusOK)
			var storedDiffB tracker.AttemptDiff
			hubfixture.Decode(t, diffReadB, &storedDiffB)
			if storedDiffB.ID != diffReceiptB.DiffID || len(storedDiffB.Files) != 1 || storedDiffB.Files[0].Patch != "+overlap-b" {
				t.Fatalf("attempt diff after delayed legacy delete = %+v; want diff %s with +overlap-b", storedDiffB, diffReceiptB.DiffID)
			}

			commentBody := fmt.Sprintf("linked comment overlap %d", i)
			commentBodyRaw, err := json.Marshal(commentBody)
			if err != nil {
				t.Fatal(err)
			}
			_, commentLegacyRef := seedDeletedLegacyAttachment(t, commentBodyRaw)

			commentDeleteStarted := make(chan struct{})
			commentResumeDelete := make(chan struct{})
			commentDeliveryDone := make(chan struct{})
			commentDelayedShared := &delayedDeleteContents{
				base:    &shared.conversationContentFixture,
				started: commentDeleteStarted,
				resume:  commentResumeDelete,
				done:    commentDeliveryDone,
			}
			commentDelayedSweeper := newConversationSweeperWithContents(repository, org, sweepClock, commentDelayedShared)
			commentSweepCtx, cancelCommentSweep := context.WithCancel(t.Context())
			commentSweepDone := make(chan error, 1)
			var commentSweepWG sync.WaitGroup
			commentSweepWG.Go(func() {
				_, err := commentDelayedSweeper.SweepAttachments(commentSweepCtx)
				commentSweepDone <- err
			})
			t.Cleanup(func() {
				cancelCommentSweep()
				select {
				case <-commentResumeDelete:
				default:
					close(commentResumeDelete)
				}
				commentSweepWG.Wait()
				commentDelayedShared.wait()
			})
			select {
			case <-commentDeleteStarted:
			case err := <-commentSweepDone:
				t.Fatalf("delayed comment sweep exited before starting delete: %v", err)
			}
			cancelCommentSweep()
			if err := <-commentSweepDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled delayed comment sweep err = %v; want context.Canceled", err)
			}

			commentScope := hubscope.NativeScope{Organization: org, Project: native.Project.ID}
			importedComment := tracker.GitHubIssueComment{
				Body: commentBody,
				Provenance: tracker.Provenance{
					Provider:   "github",
					ExternalID: fmt.Sprintf("ic_overlap_%d", i),
					CreatedAt:  now,
					UpdatedAt:  now,
				},
			}
			commentPlan, err := h.Service.PrepareLinkedIssueComment(t.Context(), commentScope, leaseA.WorkItemID, importedComment, 10, now)
			if err != nil {
				t.Fatalf("prepare linked issue comment during paused legacy delete: %v", err)
			}
			if commentPlan.Row.BodyObjectKey == commentLegacyRef.Key {
				t.Fatalf("linked issue comment reused legacy attachment key %q", commentLegacyRef.Key)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.CreateComment(t.Context(), commentPlan.Row)
				return err
			}); err != nil {
				t.Fatalf("commit linked issue comment during paused legacy delete: %v", err)
			}

			close(commentResumeDelete)
			<-commentDeliveryDone
			advanceSweepClock(conversationstore.AttachmentReclaimLease)
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("takeover sweep after linked comment overlap = %d, %v; want 1", swept, err)
			}
			commentRef := commentLegacyRef
			commentRef.Key = commentPlan.Row.BodyObjectKey
			gotCommentRaw, err := shared.ReadDetail(t.Context(), string(org), commentRef)
			if err != nil || !bytes.Equal(gotCommentRaw, commentBodyRaw) {
				t.Fatalf("linked issue comment body after delayed legacy delete = %q, %v; want %q", gotCommentRaw, err, commentBodyRaw)
			}

			// Organization model_selection_object_key protects active settings payload from legacy attachment sweep.
			orgScope := hubtest.Scope(t, hubtest.ScopeFacts{
				Credential: hubtest.SeededCredential{Organization: org, ID: hubfixture.AdminCredentialID, Hash: apikey.HashToken(h.AdminToken())},
				Admin:      true,
				Now:        sweepClock,
			})
			orgSettings := orgsettings.New(orgsettings.Deps{
				Repository:       repository,
				AccessRepository: repository,
				Details:          shared,
				Now:              sweepClock,
				Recheck: func(ctx context.Context) error {
					return repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error { return orgScope.Authorize(ctx, r, true) })
				},
				Receipt: func(context.Context, string, string, string) (json.RawMessage, bool, error) { return nil, false, nil },
			})
			wantModel := fmt.Sprintf("%s-model-%d", org, i)
			modelSelection := &config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					"code": {Model: new(wantModel)},
				},
			}
			if _, err := orgSettings.UpdateModels(t.Context(), orgScope, "models", orgsettings.ModelRequest{
				Mutation:  tracker.Mutation{IdempotencyKey: fmt.Sprintf("models-overlap-%d", i)},
				Selection: modelSelection,
			}); err != nil {
				t.Fatalf("update organization models: %v", err)
			}
			_, modelRaw, err := orgSettings.ReadModelsRaw(t.Context(), org)
			if err != nil {
				t.Fatal(err)
			}
			_, modelLegacyRef := seedDeletedLegacyAttachment(t, modelRaw)
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("sweep with organization model_selection_object_key = %d, %v; want 0, nil", swept, err)
			}
			if _, err := shared.ReadDetail(t.Context(), string(org), modelLegacyRef); err != nil {
				t.Fatalf("organization model selection blob deleted by sweep: %v", err)
			}
			gotModels, err := orgSettings.ReadModels(t.Context(), org)
			if err != nil || gotModels.Selection == nil || gotModels.Selection.Stages["code"].Model == nil || *gotModels.Selection.Stages["code"].Model != wantModel {
				t.Fatalf("ReadModels after sweeping matching attachment = %+v, %v; want Stages[code].Model=%q", gotModels, err, wantModel)
			}

			// Coordinator PrepareAnswerComment protects publication through commit against a sweep between prepare and commit.
			answerText := fmt.Sprintf("coordinator answer overlap %d", i)
			answerRaw, err := json.Marshal(answerText)
			if err != nil {
				t.Fatal(err)
			}
			_, answerLegacyRef := seedDeletedLegacyAttachment(t, answerRaw)
			var itemRow corestore.WorkItem
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				itemRow, err = r.WorkItem(t.Context(), native.Project.ID, leaseA.WorkItemID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			answerScope := hubscope.NativeScope{
				Organization: org,
				Project:      native.Project.ID,
				Credential:   hubapi.APICredential{ID: hubfixture.AdminCredentialID, Scope: hubapi.APIScopeAdmin},
			}
			answerComment, err := coordinator.PrepareAnswerComment(t.Context(), answerScope, itemRow, convID, tracker.Transition{
				Mutation:     tracker.Mutation{IdempotencyKey: fmt.Sprintf("answer-overlap-%d", i)},
				State:        "Todo",
				ReasonDetail: answerText,
			}, now, shared)
			if err != nil {
				t.Fatalf("PrepareAnswerComment: %v", err)
			}
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 1 {
				t.Fatalf("sweep between PrepareAnswerComment and commit = %d, %v; want 1, nil", swept, err)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return answerComment.Write(t.Context(), w)
			}); err != nil {
				t.Fatalf("AnswerComment.Write after sweep: %v", err)
			}
			var committedKey string
			if err := admin.QueryRowContext(t.Context(), `SELECT body_object_key FROM native_comments WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND source_key=$4`, org, native.Project.ID, leaseA.WorkItemID, "chat:"+convID+":"+fmt.Sprintf("answer-overlap-%d", i)).Scan(&committedKey); err != nil {
				t.Fatalf("query committed answer comment: %v", err)
			}
			answerRef := answerLegacyRef
			answerRef.Key = committedKey
			gotAnswerRaw, err := shared.ReadDetail(t.Context(), string(org), answerRef)
			if err != nil || !bytes.Equal(gotAnswerRaw, answerRaw) {
				t.Fatalf("committed answer comment body after sweep = %q, %v; want %q", gotAnswerRaw, err, answerRaw)
			}

			// Pending runner_project_configurations.request_payload_object_key protects the shared archive blob and its charge across sweep and replay.
			hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, native.Base+"/machines/"+string(runner.Binding.MachineID)+"/heartbeat", runner.Redemption.Credential, map[string]any{
				"display_name":      "runner",
				"capacity":          2,
				"version":           "test",
				"protocol_major":    2,
				"backend_isolation": runner.Redemption.BackendIsolation,
				"project_configuration": runnerauth.ProjectConfiguration{
					ProjectID:         string(native.Project.ID),
					Authority:         "hub_configuration",
					Registered:        true,
					RuntimeRegistered: true,
					Source:            "configured_committed_workflow",
					ObservedAt:        now,
				},
			}), http.StatusOK)
			operator := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(org), h.AdminToken())
			var currentCfg runnerauth.ProjectConfiguration
			if err := json.Unmarshal(hubfixture.MCPData(t, operator("tools/call", operatortool.LocalProjectConfiguration, operatortool.LocalProjectArguments{
				ProjectID: string(native.Project.ID),
				RunnerID:  runner.Binding.RunnerID,
			}), false), &currentCfg); err != nil {
				t.Fatalf("decode current local_project_configuration: %v", err)
			}
			if currentCfg.EffectivePolicy == nil || currentCfg.Pending {
				t.Fatalf("unexpected local_project_configuration precondition: %+v", currentCfg)
			}
			drainReqID := fmt.Sprintf("drain-overlap-%d", i)
			var queuedCfg runnerauth.ProjectConfiguration
			if err := json.Unmarshal(hubfixture.MCPData(t, operator("tools/call", "drain_local_project", operatortool.LocalProjectArguments{
				ProjectID:              string(native.Project.ID),
				RunnerID:               runner.Binding.RunnerID,
				ExpectedRunnerRevision: currentCfg.RunnerRevision,
				RequestID:              drainReqID,
				ExpectedConfigRevision: currentCfg.ConfigRevision,
				ExpectedPolicyID:       currentCfg.EffectivePolicy.ID,
			}), false), &queuedCfg); err != nil {
				t.Fatalf("decode drain_local_project response: %v", err)
			}
			if !queuedCfg.Pending || queuedCfg.RequestID != drainReqID {
				t.Fatalf("queued drain_local_project = %+v; want pending request %q", queuedCfg, drainReqID)
			}
			var intentRef attachment.ArchiveReference
			if err := admin.QueryRowContext(t.Context(), `SELECT request_payload_object_key, request_payload_sha256, request_payload_bytes, request_payload_content_bytes FROM runner_project_configurations WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, org, runner.Binding.RunnerID, native.Project.ID).Scan(&intentRef.Key, &intentRef.SHA256, &intentRef.CompressedSize, &intentRef.UncompressedSize); err != nil {
				t.Fatalf("query runner_project_configurations request_payload_object_key: %v", err)
			}
			intentRef.Codec = "gzip"
			intentRef.SchemaVersion = 1
			intentRef.Kind = "archive"
			intentRef.Retention = attachment.ArchiveRetention
			intentRaw, err := shared.ReadDetail(t.Context(), string(org), intentRef)
			if err != nil {
				t.Fatalf("read pending configuration intent payload: %v", err)
			}
			intentUpload := uploadConversationAttachmentHTTP(t, h.Handler(), native.Base, h.AdminToken(), convID, "drain-intent.json", "application/json", intentRaw)
			delIntentPath := fmt.Sprintf("%s/conversations/%s/attachments/%s", native.Base, convID, intentUpload.ID)
			hubfixture.RequireStatus(t, h.Request(t, http.MethodDelete, delIntentPath, h.AdminToken(), nil), http.StatusNoContent)

			var intentArchiveChargeBefore, tenantChargeBefore int64
			if err := admin.QueryRowContext(t.Context(), `SELECT collaboration_bytes FROM archive_objects WHERE organization_id=$1 AND object_key=$2`, org, intentRef.Key).Scan(&intentArchiveChargeBefore); err != nil {
				t.Fatalf("query archive_objects collaboration_bytes before sweep: %v", err)
			}
			if err := admin.QueryRowContext(t.Context(), `SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes'`, org).Scan(&tenantChargeBefore); err != nil {
				t.Fatalf("query hosted_usage_counters collaboration_bytes before sweep: %v", err)
			}
			if intentArchiveChargeBefore <= 0 || tenantChargeBefore < intentArchiveChargeBefore {
				t.Fatalf("charges before sweep: archive=%d tenant=%d; want positive archive charge retained in tenant counter", intentArchiveChargeBefore, tenantChargeBefore)
			}

			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("sweep with pending runner configuration request_payload_object_key = %d, %v; want 0, nil", swept, err)
			}
			if swept, err := sweeper.SweepAttachments(t.Context()); err != nil || swept != 0 {
				t.Fatalf("replayed sweep with pending runner configuration request_payload_object_key = %d, %v; want 0, nil", swept, err)
			}

			var afterSweepCfg runnerauth.ProjectConfiguration
			if err := json.Unmarshal(hubfixture.MCPData(t, operator("tools/call", operatortool.LocalProjectConfiguration, operatortool.LocalProjectArguments{
				ProjectID: string(native.Project.ID),
				RunnerID:  runner.Binding.RunnerID,
			}), false), &afterSweepCfg); err != nil {
				t.Fatalf("decode local_project_configuration after sweep: %v", err)
			}
			if !afterSweepCfg.Pending || afterSweepCfg.RequestID != drainReqID {
				t.Fatalf("local_project_configuration after sweep = %+v; want pending request %q", afterSweepCfg, drainReqID)
			}
			if gotIntent, err := shared.ReadDetail(t.Context(), string(org), intentRef); err != nil || !bytes.Equal(gotIntent, intentRaw) {
				t.Fatalf("pending configuration intent bytes after sweep = %q, %v; want preserved bytes", gotIntent, err)
			}
			var intentArchiveChargeAfter, tenantChargeAfter int64
			if err := admin.QueryRowContext(t.Context(), `SELECT collaboration_bytes FROM archive_objects WHERE organization_id=$1 AND object_key=$2`, org, intentRef.Key).Scan(&intentArchiveChargeAfter); err != nil {
				t.Fatalf("query archive_objects collaboration_bytes after sweep: %v", err)
			}
			if err := admin.QueryRowContext(t.Context(), `SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes'`, org).Scan(&tenantChargeAfter); err != nil {
				t.Fatalf("query hosted_usage_counters collaboration_bytes after sweep: %v", err)
			}
			if intentArchiveChargeAfter != intentArchiveChargeBefore || tenantChargeAfter != tenantChargeBefore {
				t.Fatalf("charges after sweep: archive=%d tenant=%d; want archive=%d tenant=%d", intentArchiveChargeAfter, tenantChargeAfter, intentArchiveChargeBefore, tenantChargeBefore)
			}
		})
	}
}
