package conversation_test

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventbroker"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type conversationContentFixture struct {
	mu           sync.Mutex
	objects      map[string][]byte
	publishErr   error
	readErr      error
	deleteErr    error
	fail         bool
	publications int
	reads        int
	deletions    int
	onIO         func() error
	beforeWrite  func(string, []byte) error
	afterPublish func(string)
	onDelete     func(string) error
}

func (f *conversationContentFixture) setFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

func (f *conversationContentFixture) setOnDelete(fn func(string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onDelete = fn
}

func (f *conversationContentFixture) setBeforeWrite(fn func(string, []byte) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beforeWrite = fn
}

func (f *conversationContentFixture) setAfterPublish(fn func(string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afterPublish = fn
}

func (f *conversationContentFixture) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	if err := f.PublishContentReference(ctx, organization, ref, content); err != nil {
		return attachment.ArchiveReference{}, err
	}
	return ref, nil
}

func (f *conversationContentFixture) PublishContentReference(_ context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if err := ref.Validate(organization); err != nil {
		return err
	}
	f.mu.Lock()
	before := f.beforeWrite
	onIO := f.onIO
	publishErr := f.publishErr
	fail := f.fail
	f.mu.Unlock()
	if onIO != nil {
		if err := onIO(); err != nil {
			return err
		}
	}
	if before != nil {
		if err := before(ref.Key, content); err != nil {
			return err
		}
	}
	if publishErr != nil {
		return publishErr
	}
	if fail {
		return errors.New("conversation content publish failed")
	}
	f.mu.Lock()
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	f.objects[ref.Key] = bytes.Clone(content)
	f.publications++
	after := f.afterPublish
	f.mu.Unlock()
	if after != nil {
		after(ref.Key)
	}
	return nil
}

func (f *conversationContentFixture) ReadContent(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if err := ref.Validate(organization); err != nil {
		return nil, err
	}
	f.mu.Lock()
	onIO := f.onIO
	readErr := f.readErr
	fail := f.fail
	f.reads++
	f.mu.Unlock()
	if onIO != nil {
		if err := onIO(); err != nil {
			return nil, err
		}
	}
	if readErr != nil {
		return nil, readErr
	}
	if fail {
		return nil, errors.New("conversation content read failed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.objects[ref.Key]
	if !ok {
		return nil, errors.New("conversation content missing")
	}
	return bytes.Clone(content), nil
}

func (f *conversationContentFixture) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	if err := ref.Validate(organization); err != nil {
		return err
	}
	f.mu.Lock()
	onIO := f.onIO
	onDelete := f.onDelete
	deleteErr := f.deleteErr
	fail := f.fail
	f.mu.Unlock()
	if onIO != nil {
		if err := onIO(); err != nil {
			return err
		}
	}
	if onDelete != nil {
		if err := onDelete(ref.Key); err != nil {
			return err
		}
	}
	if deleteErr != nil {
		return deleteErr
	}
	if fail {
		return errors.New("conversation content delete failed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return err
	}
	delete(f.objects, ref.Key)
	f.deletions++
	return nil
}

func newConversationSweeper(repository tenantstore.Repository, organization tracker.OrganizationID, clock func() time.Time) *conversations.ConversationService {
	return newConversationSweeperWithContents(repository, organization, clock, nil)
}

func newConversationSweeperWithContents(repository tenantstore.Repository, organization tracker.OrganizationID, clock func() time.Time, contents attachment.ArchiveContentStore) *conversations.ConversationService {
	broker := eventbroker.New("sweeper")
	var store *conversations.ConversationStore
	if contents != nil {
		store = &conversations.ConversationStore{Contents: contents}
	}
	service := &conversations.ConversationService{Store: store, Broker: broker, Coordinator: quietPublicationCoordinator{}}
	service.Server = conversations.NewServer(conversations.Deps{
		Config: func() conversations.Config {
			return conversations.Config{TenantRepository: repository, Now: clock}
		},
		Broker:        broker,
		Organization:  func() string { return string(organization) },
		Conversations: func() *conversations.ConversationService { return service },
	})
	return service
}

func shareConversation(t *testing.T, repository tenantstore.Repository, org tracker.OrganizationID, project tracker.ProjectID, id string) {
	t.Helper()
	if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(writer tenantstore.Writer) error {
		record, err := writer.Conversation(t.Context(), project, id)
		if err != nil {
			return err
		}
		record.Visibility = conversation.VisibilityShared
		_, err = writer.UpdateConversation(t.Context(), record, record.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConversationAttachmentCommandValidation(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	h := hubfixture.Open(t, hubfixture.Config{Conversation: &conversations.ConversationConfig{Enabled: true, ArchiveContents: objects}})
	f := newAttachmentRouteFixture(t, h)
	created := f.create(t, f.token, "Command limits")
	id := created.Conversation.ID
	elsewhereConversation := f.create(t, f.token, "Another chat")
	shareConversation(t, h.Repository, h.Primary, f.project.Project.ID, id)

	mine := f.upload(t, f.token, id, "notes.md", "text/markdown", []byte("# Notes\n"))
	elsewhere := f.upload(t, f.token, elsewhereConversation.Conversation.ID, "notes.md", "text/markdown", []byte("# Notes\n"))
	theirs := f.upload(t, f.other, id, "notes.md", "text/markdown", []byte("# Theirs\n"))

	cases := []struct {
		name        string
		attachments []string
		status      int
	}{
		{name: "own unsent attachment", attachments: []string{mine.ID}, status: http.StatusOK},
		{name: "unknown attachment", attachments: []string{conversation.NewAttachmentID()}, status: http.StatusUnprocessableEntity},
		{name: "another conversation", attachments: []string{elsewhere.ID}, status: http.StatusUnprocessableEntity},
		{name: "another principal", attachments: []string{theirs.ID}, status: http.StatusUnprocessableEntity},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			objects.mu.Lock()
			before := objects.publications
			objects.mu.Unlock()
			response := f.command(t, f.token, id, conversation.Command{Key: "cmd_" + test.name, Kind: conversation.CommandMessage, Text: "x", Attachments: test.attachments})
			hubfixture.RequireStatus(t, response, test.status)
			objects.mu.Lock()
			after := objects.publications
			objects.mu.Unlock()
			if test.status != http.StatusOK && after != before {
				t.Fatalf("rejected command published %d objects; want 0", after-before)
			}
		})
	}
}

func TestConversationAttachmentSweep(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	h := hubfixture.Open(t, hubfixture.Config{Conversation: &conversations.ConversationConfig{Enabled: true, ArchiveContents: objects}})
	f := newAttachmentRouteFixture(t, h)
	created := f.create(t, f.token, "Sweep")
	id := created.Conversation.ID
	expired := f.upload(t, f.token, id, "old.txt", "text/plain", []byte("old"))
	kept := f.upload(t, f.token, id, "new.txt", "text/plain", []byte("new"))
	bound := f.upload(t, f.token, id, "sent.txt", "text/plain", []byte("sent"))
	hubfixture.RequireStatus(t, f.command(t, f.token, id, conversation.Command{Key: "cmd_sweep", Kind: conversation.CommandMessage, Text: "x", Attachments: []string{bound.ID}}), http.StatusOK)

	if _, err := h.Admin.ExecContext(t.Context(), "UPDATE conversation_attachments SET expires_at=$3 WHERE organization_id=$1 AND id=$2", h.Primary, expired.ID, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	swept, err := newConversationSweeper(h.Repository, h.Primary, h.Config.Clock).SweepAttachments(t.Context())
	if err != nil {
		t.Fatalf("sweepAttachments: %v", err)
	}
	if swept != 1 {
		t.Fatalf("sweepAttachments swept %d, want 1", swept)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, expired.URL, f.token, nil), http.StatusNotFound)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, kept.URL, f.token, nil), http.StatusOK)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, bound.URL, f.token, nil), http.StatusOK)
	for _, live := range []struct {
		upload conversation.AttachmentUpload
		text   string
	}{{kept, "new"}, {bound, "sent"}} {
		var stored conversationstore.Attachment
		if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
			owner, ok := r.(conversationstore.AttachmentReader)
			if !ok {
				return conversations.ConversationContentUnavailable()
			}
			var err error
			stored, err = owner.ConversationAttachment(t.Context(), f.project.Project.ID, id, live.upload.ID)
			return err
		}); err != nil || stored.ContentID == "" {
			t.Fatalf("live attachment lost its object reference: %v", err)
		}
		var object conversationstore.ContentObject
		if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			object, err = r.ConversationContent(t.Context(), stored.ContentID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		content, err := objects.ReadContent(t.Context(), string(h.Primary), object.Reference)
		if err != nil || string(content) != live.text {
			t.Fatalf("live attachment content=%q want=%q err=%v", content, live.text, err)
		}
	}
}

func TestConversationAttachmentUploadRefusesExtraParts(t *testing.T) {
	t.Parallel()
	h := openConversationTestHub(t)
	f := newAttachmentRouteFixture(t, h)
	created := f.create(t, f.token, "Parts")
	id := created.Conversation.ID
	var initialBlobs int
	if err := h.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", h.Primary).Scan(&initialBlobs); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		build func(*multipart.Writer)
	}{
		{
			name: "a second file part",
			build: func(writer *multipart.Writer) {
				for range 2 {
					part, err := writer.CreateFormFile("file", "notes.md")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := part.Write([]byte("# Notes\n")); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "an unknown field",
			build: func(writer *multipart.Writer) {
				part, err := writer.CreateFormFile("file", "notes.md")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := part.Write([]byte("# Notes\n")); err != nil {
					t.Fatal(err)
				}
				if err := writer.WriteField("conversation_id", "cnv_elsewhere"); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			test.build(writer)
			if err := writer.WriteField("idempotency_key", hubapi.NewID("idem")); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, f.project.Base+"/conversations/"+id+"/attachments", bytes.NewReader(body.Bytes()))
			request.Header.Set("Content-Type", writer.FormDataContentType())
			request.Header.Set("Authorization", "Bearer "+f.token)
			response := httptest.NewRecorder()
			h.Handler().ServeHTTP(response, request)
			hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
		})
	}

	request := httptest.NewRequest(http.MethodPost, f.project.Base+"/conversations/"+id+"/attachments", strings.NewReader(`{"file":"notes.md"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+f.token)
	response := httptest.NewRecorder()
	h.Handler().ServeHTTP(response, request)
	hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)

	var blobs int
	if err := h.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", h.Primary).Scan(&blobs); err != nil {
		t.Fatal(err)
	}
	blobs -= initialBlobs
	if blobs != 0 {
		t.Fatalf("blobs after refused uploads = %d, want 0", blobs)
	}
}
