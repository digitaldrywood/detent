package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type conversationContentFixture struct {
	mu             sync.Mutex
	content        map[string][]byte
	uploaded       []attachment.ArchiveReference
	fail           bool
	commitThenFail bool
	onIO           func() error
	onContextIO    func(context.Context) error
	publications   int
}

func (s *conversationContentFixture) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	if err := s.PublishContentReference(ctx, organization, ref, content); err != nil {
		return attachment.ArchiveReference{}, err
	}
	return ref, nil
}

func (s *conversationContentFixture) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if s.onContextIO != nil {
		if err := s.onContextIO(ctx); err != nil {
			return err
		}
	}
	if s.onIO != nil {
		if err := s.onIO(); err != nil {
			return err
		}
	}
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publications++
	if s.fail {
		return errors.New("object store unavailable")
	}
	if s.content == nil {
		s.content = map[string][]byte{}
	}
	s.content[ref.Key] = bytes.Clone(content)
	s.uploaded = append(s.uploaded, ref)
	if s.commitThenFail {
		return errors.New("upload response lost")
	}
	return nil
}

func (s *conversationContentFixture) ReadContent(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if s.onContextIO != nil {
		if err := s.onContextIO(ctx); err != nil {
			return nil, err
		}
	}
	if s.onIO != nil {
		if err := s.onIO(); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	content, ok := s.content[ref.Key]
	if !ok {
		return nil, errors.New("object missing")
	}
	return bytes.Clone(content), nil
}

func (s *conversationContentFixture) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	if s.onContextIO != nil {
		if err := s.onContextIO(ctx); err != nil {
			return err
		}
	}
	if s.onIO != nil {
		if err := s.onIO(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	if s.fail {
		return errors.New("object store unavailable")
	}
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return err
	}
	delete(s.content, ref.Key)
	return nil
}

func (s *conversationContentFixture) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

func TestConversationPayloadRequiresPublication(t *testing.T) {
	t.Parallel()
	for _, configured := range []bool{false, true} {
		t.Run(strconv.FormatBool(configured), func(t *testing.T) {
			objects := &conversationContentFixture{}
			f := newConversationWorkerFixture(t, objects)
			requireNativeStatus(t, f.bind(t, f.bindBody()), http.StatusOK)
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-publication", "turn_id": "turn-publication"}, map[string]any{"type": "delta", "provider_item_id": "publication-message", "text": "private content"}), http.StatusAccepted)
			admin := nativeAttemptTestDatabase(t, f.nativeFixture)
			counts := func() (messages, events, attachments int) {
				t.Helper()
				if err := admin.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2),(SELECT count(*) FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2),(SELECT count(*) FROM conversation_attachments WHERE organization_id=$1 AND conversation_id=$2)`, f.project.OrganizationID, f.record.ID).Scan(&messages, &events, &attachments); err != nil {
					t.Fatal(err)
				}
				return
			}
			beforeMessages, beforeEvents, beforeAttachments := counts()
			if beforeMessages != 1 {
				t.Fatalf("publication fixture messages=%d, want 1", beforeMessages)
			}
			beforePublications := objects.publications
			if configured {
				objects.setFail(true)
			} else {
				f.chat.Store.Contents = nil
			}
			message := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations/"+f.record.ID+"/commands", f.token, conversation.Command{Key: "publication-message", Kind: conversation.CommandMessage, Text: "unpublished private message"})
			if message.Code < 400 {
				t.Fatalf("unpublished message was accepted: status=%d", message.Code)
			}
			event := f.turnEvents(t, map[string]any{"type": "item", "kind": "tool", "provider_item_id": "publication-tool", "summary": "private event", "data": map[string]any{"tool": "example"}})
			if event.Code < 400 {
				t.Fatalf("unpublished event was accepted: status=%d", event.Code)
			}
			delta := f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "publication-message", "text": "more private text"})
			if delta.Code < 400 {
				t.Fatalf("unpublished delta was accepted: status=%d", delta.Code)
			}
			if configured && objects.publications <= beforePublications {
				t.Fatal("fixture never attempted publication")
			}
			messages, events, attachments := counts()
			if messages != beforeMessages || events != beforeEvents || attachments != beforeAttachments {
				t.Fatalf("failed publication left messages=%d events=%d attachments=%d; want %d/%d/%d", messages, events, attachments, beforeMessages, beforeEvents, beforeAttachments)
			}
			f.chat.Store.Contents = objects
			stored := f.messages(t)
			if len(stored) != 1 {
				t.Fatalf("failed publication changed message population: %d", len(stored))
			}
			for _, message := range stored {
				if message.Text != "private content" {
					t.Fatalf("failed publication changed content: %q", message.Text)
				}
			}

		})
	}
}

func postgresContentTestMessage(t *testing.T, f *postgresStorageArchiveFixture, conversationID string, role conversation.Role, text string, delivery conversation.Delivery) conversationMessageRecord {
	t.Helper()
	message := conversationMessageRecord{ID: conversation.NewMessageID(), ConversationID: conversationID, Role: role, Kind: conversation.MessageText, Text: text, Delivery: delivery, Actor: conversation.Actor{Kind: conversation.ActorHuman, PrincipalID: f.scope.Credential.ID}, CreatedAt: f.now(), UpdatedAt: f.now()}
	raw, err := json.Marshal(conversationContent{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := f.service.conversations.Store.PublishPayload(t.Context(), string(f.project.OrganizationID), raw)
	if err != nil {
		t.Fatal(err)
	}
	message.ContentID = contentArchiveID(string(f.project.OrganizationID), ref)
	f.write(t, func(w tenantstore.Writer) error {
		if err := w.PutConversationContent(t.Context(), conversationstore.ContentObject{OrganizationID: f.project.OrganizationID, ID: message.ContentID, Reference: ref, CreatedAt: f.now()}); err != nil {
			return err
		}
		row, err := w.CreateMessage(t.Context(), conversationMessageToStore(f.project.OrganizationID, message))
		if err == nil {
			message = conversationMessageFromStore(row)
		}
		return err
	})
	message.Text = text
	return message
}

func postgresContentTestDelta(t *testing.T, f *postgresStorageArchiveFixture, message conversationMessageRecord, text string, offset int64) attachment.ArchiveReference {
	t.Helper()
	raw, err := json.Marshal(conversationDeltaFact{MessageID: message.ID, Text: text, Offset: offset, Bytes: len(text)})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := f.service.conversations.Store.PublishPayload(t.Context(), string(f.project.OrganizationID), raw)
	if err != nil {
		t.Fatal(err)
	}
	id := contentArchiveID(string(f.project.OrganizationID), ref)
	f.write(t, func(w tenantstore.Writer) error {
		if err := w.PutConversationContent(t.Context(), conversationstore.ContentObject{OrganizationID: f.project.OrganizationID, ID: id, Reference: ref, CreatedAt: f.now()}); err != nil {
			return err
		}
		_, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{OrganizationID: f.project.OrganizationID, ConversationID: message.ConversationID, Event: conversation.Event{Type: conversation.EventMessageDelta, Data: raw, CreatedAt: f.now()}, ContentReference: id})
		return err
	})
	return ref
}

func TestConversationSnapshotIgnoresStoredDeltas(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"snapshot", "messages"} {
		for _, tt := range []struct {
			name              string
			completed, legacy bool
		}{{name: "active"}, {name: "completed", completed: true}, {name: "legacy active", legacy: true}, {name: "legacy completed", completed: true, legacy: true}} {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				f := newPostgresStorageArchiveFixture(t)
				issue := f.closed(t)
				record := f.messages(t, issue.WorkItemID, 0, conversation.VisibilityShared)
				text := "stored prefix 🌍"
				delivery := conversation.DeliveryCompleted
				if !tt.completed {
					text += " and suffix"
					delivery = conversation.DeliveryResponding
				}
				message := postgresContentTestMessage(t, f, record.ID, conversation.RoleAssistant, text, delivery)
				for _, delta := range []struct {
					text   string
					offset int64
				}{{"stored ", 0}, {"prefix 🌍", int64(len("stored "))}, {" and suffix", int64(len("stored prefix 🌍"))}} {
					ref := postgresContentTestDelta(t, f, message, delta.text, delta.offset)
					f.bodies.mu.Lock()
					delete(f.bodies.content, ref.Key)
					f.bodies.mu.Unlock()
				}
				if tt.legacy {
					if _, err := nativeAttemptTestDatabase(t, f.nativeFixture).ExecContext(t.Context(), `UPDATE conversation_messages SET stored_text_bytes=NULL WHERE organization_id=$1 AND id=$2`, f.project.OrganizationID, message.ID); err != nil {
						t.Fatal(err)
					}
				}
				reads := 0
				f.bodies.onIO = func() error { reads++; return nil }
				deltaQueries := 0
				readContext := conversationObjectIOContext(t, f.bodies, func(_ time.Time, query string) {
					if strings.Contains(query, "FROM conversation_events") && strings.Contains(query, "delta_offset") {
						deltaQueries++
					}
				})
				var raw json.RawMessage
				var err error
				if endpoint == "snapshot" {
					raw, err = f.service.readConversationSnapshot(readContext, f.scope, record.ID)
				} else {
					raw, err = f.service.readConversationMessages(readContext, f.scope, record.ID, 0, 10)
				}
				if err != nil {
					t.Fatalf("canonical read touched unavailable retained delta objects: %v", err)
				}
				var response conversationSnapshot
				if err := json.Unmarshal(raw, &response); err != nil {
					t.Fatal(err)
				}
				if len(response.Messages) != 1 || response.Messages[0].Text != text {
					t.Fatalf("message content changed: %+v", response.Messages)
				}
				if deltaQueries != 0 {
					t.Fatalf("canonical message read queried retained deltas %d times", deltaQueries)
				}
				if reads != 1 {
					t.Fatalf("canonical message read fetched %d objects, want 1", reads)
				}
			})
		}
	}
}

func TestConversationCanonicalReadRejectsInvalidBodyLength(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		stored, declared int64
	}{{"stored bytes", 1, 2}, {"declared bytes", 2, 1}} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPostgresStorageArchiveFixture(t)
			issue := f.closed(t)
			record := f.messages(t, issue.WorkItemID, 0, conversation.VisibilityShared)
			message := postgresContentTestMessage(t, f, record.ID, conversation.RoleAssistant, "xx", conversation.DeliveryResponding)
			if _, err := nativeAttemptTestDatabase(t, f.nativeFixture).ExecContext(t.Context(), `UPDATE conversation_messages SET stored_text_bytes=$3,text_bytes=$4 WHERE organization_id=$1 AND id=$2`, f.project.OrganizationID, message.ID, tt.stored, tt.declared); err != nil {
				t.Fatal(err)
			}
			if _, err := f.service.readConversationMessages(t.Context(), f.scope, record.ID, 0, 10); err == nil {
				t.Fatal("canonical content exceeding its persisted byte boundary was accepted")
			}
		})
	}
}

type conversationIOProbeKey struct{}

func conversationObjectIOContext(t *testing.T, objects *conversationContentFixture, statements ...func(time.Time, string)) context.Context {
	t.Helper()
	type span struct{ start, end time.Time }
	var mu sync.Mutex
	var spans []span
	var operations []time.Time
	marker := new(byte)
	objects.onContextIO = func(ctx context.Context) error {
		if ctx.Value(conversationIOProbeKey{}) == marker {
			mu.Lock()
			operations = append(operations, time.Now())
			mu.Unlock()
		}
		return nil
	}
	ctx := context.WithValue(t.Context(), conversationIOProbeKey{}, marker)
	ctx = postgres.WithTransactionTiming(ctx, func(name string, start time.Time) {
		if name == "pg_callback" {
			mu.Lock()
			spans = append(spans, span{start, time.Now()})
			mu.Unlock()
		}
	}, statements...)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(spans) == 0 || len(operations) == 0 {
			t.Fatalf("missing attributable transaction/object evidence: spans=%d operations=%d", len(spans), len(operations))
		}
		for _, operation := range operations {
			for _, transaction := range spans {
				if !operation.Before(transaction.start) && !operation.After(transaction.end) {
					t.Error("object I/O held its operation's PostgreSQL transaction")
				}
			}
		}
	})
	return ctx
}

func TestConversationObjectReadsReleaseDatabaseTransactions(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"snapshot", "messages"} {
		t.Run(endpoint, func(t *testing.T) {
			f := newPostgresStorageArchiveFixture(t)
			issue := f.closed(t)
			record := f.messages(t, issue.WorkItemID, 0, conversation.VisibilityPrivate)
			message := postgresContentTestMessage(t, f, record.ID, conversation.RoleAssistant, "streamed text", conversation.DeliveryResponding)
			saved := postgresContentTestMessage(t, f, record.ID, conversation.RoleUser, "saved text", conversation.DeliverySaved)
			delta := postgresContentTestDelta(t, f, message, "streamed text", 0)
			question := conversation.Question{ID: conversation.NewQuestionID(), ConversationID: record.ID, MessageID: message.ID, Status: conversation.QuestionPending, Prompts: []conversation.Prompt{{ID: "prompt", Question: "Continue?"}}, CreatedAt: f.now(), UpdatedAt: f.now()}
			f.write(t, func(w tenantstore.Writer) error {
				return w.UpsertQuestion(t.Context(), conversationstore.Question{OrganizationID: f.project.OrganizationID, ConversationID: record.ID, Question: question})
			})
			ctx := conversationObjectIOContext(t, f.bodies)
			read := func(scope hubscope.NativeScope) (json.RawMessage, error) {
				if endpoint == "snapshot" {
					return f.service.readConversationSnapshot(ctx, scope, record.ID)
				}
				return f.service.readConversationMessages(ctx, scope, record.ID, 0, 10)
			}
			reads := 0
			f.bodies.onIO = func() error { reads++; return nil }
			other := conversationFixturePrincipal(t, f.nativeFixture, "different-owner")
			otherCredential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(other.Token), "", "")
			if err != nil || status != http.StatusOK {
				t.Fatalf("authenticate different owner: status=%d error=%v", status, err)
			}
			denied := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: otherCredential}
			_, err = read(denied)
			var deniedError *hubapi.NativeError
			if !errors.As(err, &deniedError) || deniedError.Code != "not_found" {
				t.Fatalf("unauthorized read result=%v", err)
			}
			if reads != 0 {
				t.Fatalf("unauthorized read fetched %d objects", reads)
			}
			f.bodies.onIO = func() error {
				reads++
				if reads == 1 {
					f.bodies.mu.Lock()
					delete(f.bodies.content, delta.Key)
					f.bodies.mu.Unlock()
				}
				return nil
			}
			raw, err := read(f.scope)
			if err != nil {
				t.Fatal(err)
			}
			var response conversationSnapshot
			if err := json.Unmarshal(raw, &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Messages) != 2 || response.Messages[0].Text != "streamed text" || response.Messages[1].Text != saved.Text {
				t.Fatalf("streamed message changed: %+v", response.Messages)
			}
			if endpoint == "snapshot" {
				var snapshot struct {
					Questions []struct {
						ID      string                `json:"id"`
						Prompts []conversation.Prompt `json:"questions"`
					} `json:"questions"`
				}
				if err := json.Unmarshal(raw, &snapshot); err != nil {
					t.Fatal(err)
				}
				if len(snapshot.Questions) != 1 || snapshot.Questions[0].ID != question.ID || !reflect.DeepEqual(snapshot.Questions[0].Prompts, question.Prompts) {
					t.Fatalf("question changed: %+v", snapshot.Questions)
				}
			}
			if reads < 2 {
				t.Fatalf("expected canonical message object reads, got %d", reads)
			}
		})
	}
}

func TestConversationPublicationRechecksTokenExpiry(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	now := time.Now().UTC().Truncate(time.Second)
	var clockMu sync.Mutex
	f := newConversationAPIFixture(t, &ConversationConfig{Enabled: true, ArchiveContents: objects}, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	record := f.create(t, f.token, map[string]any{"title": "publication expiry"}).Conversation
	var beforeBytes int64
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		beforeBytes, err = r.CollaborationBytes(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	beforeUploaded := len(objects.uploaded)
	if result, err := nativeAttemptTestDatabase(t, f.nativeFixture).ExecContext(t.Context(), "UPDATE api_tokens SET expires_at=$1 WHERE organization_id=$2 AND id=$3", now.Add(time.Minute), f.project.OrganizationID, f.ownerID); err != nil {
		t.Fatal(err)
	} else if count, err := result.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("expiry rows=%d, error=%v", count, err)
	}
	calls := 0
	objects.onIO = func() error {
		calls++
		if calls == 1 {
			clockMu.Lock()
			now = now.Add(2 * time.Minute)
			clockMu.Unlock()
		}
		return nil
	}
	response := f.command(t, f.token, record.ID, conversation.Command{Key: "expires-during-publication", Kind: conversation.CommandMessage, Text: "private message"})
	if response.Code == http.StatusAccepted || response.Code == http.StatusOK {
		t.Fatalf("expired credential committed after publication: status=%d", response.Code)
	}
	if calls < 1 {
		t.Fatal("fixture did not advance the clock during publication")
	}
	uploaded := objects.uploaded[beforeUploaded:]
	if len(uploaded) == 0 {
		t.Fatal("expired publication uploaded no objects")
	}
	wantBytes := beforeBytes
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		for _, ref := range uploaded {
			object, err := r.ArchiveObjectByReference(t.Context(), ref)
			if err != nil {
				return err
			}
			if object.Reference != ref || object.CollaborationBytes != ref.CompressedSize {
				t.Errorf("uploaded object %s collaboration_bytes=%d want %d", ref.Key, object.CollaborationBytes, ref.CompressedSize)
			}
			wantBytes += ref.CompressedSize
		}
		used, err := r.CollaborationBytes(t.Context())
		if err != nil {
			return err
		}
		if used != wantBytes {
			t.Errorf("collaboration_bytes after expired token = %d, want %d", used, wantBytes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var messages, events int
	if err := nativeAttemptTestDatabase(t, f.nativeFixture).QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2),(SELECT count(*) FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2)", f.project.OrganizationID, record.ID).Scan(&messages, &events); err != nil || messages != 0 || events != 0 {
		t.Fatalf("expired write left messages=%d events=%d error=%v", messages, events, err)
	}
}

func TestConversationQuotaRejectionChargesUploadedObjects(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	objects := &conversationContentFixture{}
	f := newConversationAPIFixture(t, &ConversationConfig{Enabled: true, ArchiveContents: objects}, func() time.Time { return now })
	f.service.database.hostedOrganization = f.project.OrganizationID
	planRef := billingstore.PlanReference{ID: "conversation-quota", Version: 1}
	setAllowance := func(limit int64) {
		t.Helper()
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			plan := billingstore.Plan{
				OrganizationID: f.project.OrganizationID,
				PlanReference:  planRef,
				Name:           "Conversation quota",
				Features:       []string{"collaboration"},
				Allowances:     map[string]int64{"collaboration_bytes": limit},
			}
			_, err := w.BillingPlan(t.Context(), planRef)
			if errors.Is(err, corestore.ErrNotFound) {
				if err := w.CreateBillingPlan(t.Context(), plan); err != nil {
					return err
				}
				return w.SetBillingAssignment(t.Context(), billingstore.Assignment{OrganizationID: f.project.OrganizationID, Base: planRef}, 0)
			}
			if err != nil {
				return err
			}
			return w.ReplaceBillingPlan(t.Context(), plan)
		}); err != nil {
			t.Fatal(err)
		}
		f.service.database.hostedRuntime.Store(&hostedplans.RuntimeConfig{
			Plans: hostedplans.HostedPlansConfig{
				Base:             hostedplans.PlanReference{ID: planRef.ID, Version: planRef.Version},
				WindowSeconds:    60,
				RetentionWindows: 10,
			},
		})
	}
	readBytes := func() int64 {
		t.Helper()
		var used int64
		if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			used, err = r.CollaborationBytes(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return used
	}

	// Zero headroom refuses before any upload.
	before := readBytes()
	setAllowance(before)
	beforePubs := objects.publications
	resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, map[string]any{
		"key":           "quota-zero-headroom",
		"title":         "Quota refused",
		"first_message": map[string]string{"key": "msg-zero", "text": "must not upload"},
	})
	requireNativeStatus(t, resp, http.StatusTooManyRequests)
	if objects.publications != beforePubs {
		t.Fatalf("zero-headroom quota refusal uploaded %d objects; want 0", objects.publications-beforePubs)
	}
	if used := readBytes(); used != before {
		t.Fatalf("zero-headroom quota refusal changed collaboration_bytes to %d; want %d", used, before)
	}

	// Headroom for the conversation record payload but not the opening message:
	// the first uploaded object stays registered and charged, and the second is not uploaded.
	probeRecord := conversationRecord{ID: conversation.NewConversationID(), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, OwnerPrincipalID: f.ownerID, Origin: "user", Title: "Partial quota", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now}, CreatedAt: now, UpdatedAt: now, Revision: 1}
	probePayload, err := recordPayload(probeRecord)
	if err != nil {
		t.Fatal(err)
	}
	probeArchive, err := messageContent(conversationMessageRecord{Data: probePayload})
	if err != nil {
		t.Fatal(err)
	}
	probeRef, _, err := attachment.PrepareArchive(string(f.project.OrganizationID), 1, bytes.NewReader(probeArchive))
	if err != nil {
		t.Fatal(err)
	}
	setAllowance(before + probeRef.CompressedSize + 8)
	beforePubs = objects.publications
	beforeUploaded := len(objects.uploaded)
	resp = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, map[string]any{
		"key":           "quota-after-first-upload",
		"title":         "Partial quota",
		"first_message": map[string]string{"key": "msg-partial", "text": strings.Repeat("quota overflow payload ", 40)},
	})
	requireNativeStatus(t, resp, http.StatusTooManyRequests)
	uploaded := objects.uploaded[beforeUploaded:]
	if len(uploaded) != 1 || objects.publications-beforePubs != 1 {
		t.Fatalf("partial quota refusal uploaded %d objects (publications=%d); want 1", len(uploaded), objects.publications-beforePubs)
	}
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		object, err := r.ArchiveObjectByReference(t.Context(), uploaded[0])
		if err != nil {
			return err
		}
		if object.Reference != uploaded[0] || object.CollaborationBytes != uploaded[0].CompressedSize {
			t.Errorf("uploaded object collaboration_bytes=%d want %d", object.CollaborationBytes, uploaded[0].CompressedSize)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if used := readBytes(); used != before+uploaded[0].CompressedSize {
		t.Fatalf("collaboration_bytes after partial quota refusal = %d, want %d", used, before+uploaded[0].CompressedSize)
	}

	// Archive endpoint refuses before upload when quota is exhausted.
	setAllowance(before + 1<<20)
	created := f.create(t, f.token, map[string]any{"title": "Archive quota"}).Conversation
	afterCreate := readBytes()
	setAllowance(afterCreate)
	beforePubs = objects.publications
	archiveResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations/"+created.ID+"/archive", f.token, nil)
	requireNativeStatus(t, archiveResp, http.StatusTooManyRequests)
	if objects.publications != beforePubs {
		t.Fatalf("archive quota refusal uploaded %d objects; want 0", objects.publications-beforePubs)
	}
}

func TestConversationRejectedCreateDoesNotPublish(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		key                string
		subject            string
		noFeature          bool
		conflict           bool
		crossProjectReplay bool
		restrictedAudience bool
		status             int
	}{
		{name: "missing feature", key: "create-feature", noFeature: true, status: http.StatusTooManyRequests},
		{name: "missing key", status: http.StatusUnprocessableEntity},
		{name: "long key", key: strings.Repeat("k", 129), status: http.StatusUnprocessableEntity},
		{name: "missing subject", key: "create-subject", subject: "wi_missing", status: http.StatusNotFound},
		{name: "idempotency conflict", key: "create-conflict", conflict: true, status: http.StatusConflict},
		{name: "cross-project key replay", key: "create-cross-project", crossProjectReplay: true, status: http.StatusConflict},
		{name: "restricted read audience replay", key: "create-restricted-audience", restrictedAudience: true, status: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := &conversationContentFixture{}
			f := newConversationAPIFixture(t, &ConversationConfig{Enabled: true, ArchiveContents: objects})
			requestBody := map[string]any{
				"key": test.key, "subject_work_item_id": test.subject,
				"first_message": map[string]string{"key": "first-message", "text": "rejected opening message"},
			}
			targetBase := f.base
			if test.conflict {
				initial := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, map[string]any{
					"key":   test.key,
					"title": "Original conversation",
				})
				requireNativeStatus(t, initial, http.StatusCreated)
			}
			if test.crossProjectReplay {
				initial := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, requestBody)
				requireNativeStatus(t, initial, http.StatusCreated)
				otherProject := tracker.ProjectID(hubapi.NewID("prj"))
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.project.OrganizationID, ID: otherProject, Name: "Other project", Profile: "native", RequireDependencies: true}, States: nativeFixtureStates()}); err != nil {
						return err
					}
					return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.project.OrganizationID, TokenID: f.ownerID, ProjectID: otherProject})
				}); err != nil {
					t.Fatal(err)
				}
				targetBase = "/api/v2/organizations/" + string(f.project.OrganizationID) + "/projects/" + string(otherProject)
			}
			if test.restrictedAudience {
				initial := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, requestBody)
				requireNativeStatus(t, initial, http.StatusCreated)
				var created conversationCreateResponse
				if err := json.Unmarshal(initial.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				if result, err := nativeAttemptTestDatabase(t, f.nativeFixture).ExecContext(t.Context(), `UPDATE conversations SET read_audience='different-audience' WHERE organization_id=$1 AND id=$2`, f.project.OrganizationID, created.Conversation.ID); err != nil {
					t.Fatal(err)
				} else if count, err := result.RowsAffected(); err != nil || count != 1 {
					t.Fatalf("read_audience update rows=%d, error=%v", count, err)
				}
			}
			if test.noFeature {
				featureless := billingstore.PlanReference{ID: "example-featureless", Version: 1}
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					assignment, err := w.BillingAssignment(t.Context())
					if errors.Is(err, corestore.ErrNotFound) {
						if err := w.CreateBillingPlan(t.Context(), billingstore.Plan{OrganizationID: f.project.OrganizationID, PlanReference: featureless, Name: "Example featureless", Features: []string{}, Allowances: map[string]int64{}}); err != nil {
							return err
						}
						if err := w.SetBillingAssignment(t.Context(), billingstore.Assignment{OrganizationID: f.project.OrganizationID, Base: featureless}, 0); err != nil {
							return err
						}
						assignment, err = w.BillingAssignment(t.Context())
					}
					if err != nil {
						return err
					}
					plans := []billingstore.PlanReference{assignment.Base}
					if assignment.Subscription != nil {
						plans = append(plans, *assignment.Subscription)
					}
					for _, reference := range plans {
						plan, err := w.BillingPlan(t.Context(), reference)
						if err != nil {
							return err
						}
						plan.Features = []string{}
						if err := w.ReplaceBillingPlan(t.Context(), plan); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if f.service.database.plansService().Plans() == nil {
					f.service.database.hostedRuntime.Store(&hostedplans.RuntimeConfig{Plans: hostedplans.HostedPlansConfig{Base: hostedplans.PlanReference{ID: featureless.ID, Version: featureless.Version}, WindowSeconds: 60, RetentionWindows: 10}})
				}
			}
			var beforeBytes int64
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				beforeBytes, err = r.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			before := objects.publications
			response := performHubAPIRequest(t, f.service, http.MethodPost, targetBase+"/conversations", f.token, requestBody)
			requireNativeStatus(t, response, test.status)
			if objects.publications != before {
				t.Fatalf("rejected conversation published %d objects; want 0", objects.publications-before)
			}
			var afterBytes int64
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				afterBytes, err = r.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if afterBytes != beforeBytes {
				t.Fatalf("rejected conversation changed collaboration_bytes from %d to %d", beforeBytes, afterBytes)
			}
		})
	}
}

func TestConversationRejectedTurnBatchDoesNotPublish(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		event  map[string]any
		status int
	}{
		{name: "unknown event", event: map[string]any{"type": "unknown"}, status: http.StatusUnprocessableEntity},
		{name: "invalid execution status", event: map[string]any{"type": "execution_status", "status": "invalid"}, status: http.StatusUnprocessableEntity},
		{name: "missing turn", event: map[string]any{"type": "turn_started"}, status: http.StatusUnprocessableEntity},
		{name: "another turn", event: map[string]any{"type": "turn_started", "turn_id": "other-turn"}, status: http.StatusConflict},
		{name: "missing item", event: map[string]any{"type": "delta", "text": "suffix"}, status: http.StatusUnprocessableEntity},
		{name: "long delta", event: map[string]any{"type": "delta", "provider_item_id": "delta", "text": strings.Repeat("x", conversationMaxDeltaBytes+1)}, status: http.StatusUnprocessableEntity},
		{name: "invalid kind", event: map[string]any{"type": "item", "kind": "unknown", "summary": "invalid"}, status: http.StatusUnprocessableEntity},
		{name: "invalid item data", event: map[string]any{"type": "item", "kind": "tool", "data": []string{"invalid"}}, status: http.StatusUnprocessableEntity},
		{name: "missing question request", event: map[string]any{"type": "question_opened"}, status: http.StatusUnprocessableEntity},
		{name: "invalid prompts", event: map[string]any{"type": "question_opened", "request_id": "question"}, status: http.StatusUnprocessableEntity},
		{name: "missing control key", event: map[string]any{"type": "control_result", "status": "delivered"}, status: http.StatusUnprocessableEntity},
		{name: "unknown control key", event: map[string]any{"type": "control_result", "key": "missing-control", "status": "delivered"}, status: http.StatusUnprocessableEntity},
		{name: "missing completed turn", event: map[string]any{"type": "turn_completed", "status": "completed"}, status: http.StatusUnprocessableEntity},
		{name: "completed another turn", event: map[string]any{"type": "turn_completed", "turn_id": "other-turn", "status": "completed"}, status: http.StatusConflict},
		{name: "invalid completion status", event: map[string]any{"type": "turn_completed", "turn_id": "active-turn", "status": "unknown"}, status: http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := &conversationContentFixture{}
			f := newConversationWorkerFixture(t, objects)
			requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "turn_id": "active-turn"}), http.StatusAccepted)
			before := objects.publications
			response := f.turnEvents(t,
				map[string]any{"type": "item", "kind": "tool", "summary": "valid earlier event", "data": map[string]string{"output": "payload"}},
				test.event,
			)
			requireNativeStatus(t, response, test.status)
			if objects.publications != before {
				t.Fatalf("rejected batch published %d objects; want 0", objects.publications-before)
			}
		})
	}
}

func TestConversationUsesExistingArchiveBackend(t *testing.T) {
	t.Parallel()
	objects := map[string][]byte{}
	writes := 0
	server := &Service{database: &database{}, notifications: newNotificationBroker(), config: Config{Logger: discardLogger(), Clock: time.Now}}
	server.config.Content = func(_ context.Context, request entryauthority.ContentRequest) ([]byte, error) {
		if request.Write {
			writes++
			objects[request.Reference.Key] = bytes.Clone(request.Data)
		}
		data, ok := objects[request.Reference.Key]
		if !ok {
			return nil, errors.New("object missing")
		}
		return bytes.Clone(data), nil
	}
	chat := newConversationService(server, (ConversationConfig{Enabled: true}).Normalized())
	server.conversations = chat
	t.Cleanup(chat.Stop)
	for index := range 2 {
		text := "archive message " + strconv.Itoa(index)
		payload, err := messageContent(conversationMessageRecord{Text: text})
		if err != nil {
			t.Fatal(err)
		}
		ref, err := chat.Store.PublishPayload(t.Context(), "org_example", payload)
		if err != nil {
			t.Fatal(err)
		}
		var got conversationContent
		if err := server.readConversationObject(t.Context(), "org_example", ref, &got); err != nil {
			t.Fatal(err)
		}
		if got.Text != text {
			t.Fatalf("archive message = %q, want %q", got.Text, text)
		}
	}
	if writes != 2 || len(objects) != 2 {
		t.Fatalf("archive writes=%d objects=%d", writes, len(objects))
	}
}
