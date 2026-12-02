package conversation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventbroker"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type apiConversationFixture struct {
	hubfixture.Native
	ownerID string
	other   string
	otherID string
	objects *conversationContentFixture
}

type apiConversationDispatchFunc func(context.Context, tenantstore.Writer, tracker.ProjectID, string, leasestore.Fence, time.Time) error

func (f apiConversationDispatchFunc) RequestDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	return f(ctx, writer, project, item, fence, at)
}

func (f apiConversationDispatchFunc) QueueDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	return f(ctx, writer, project, item, fence, at)
}

func newAPIConversationFixture(t *testing.T, cfg *hubserver.ConversationConfig) apiConversationFixture {
	t.Helper()
	return newAPIConversationFixtureConfig(t, cfg, hubfixture.Config{})
}

func newAPIConversationFixtureConfig(t *testing.T, cfg *hubserver.ConversationConfig, config hubfixture.Config) apiConversationFixture {
	t.Helper()
	if cfg == nil {
		cfg = &hubserver.ConversationConfig{Enabled: true}
	}
	objects, _ := cfg.ArchiveContents.(*conversationContentFixture)
	if cfg.ArchiveContents == nil {
		objects = &conversationContentFixture{}
		cfg.ArchiveContents = objects
	}
	config.Conversation = cfg
	f := hubfixture.NewDefaultNative(t, config)
	now := f.Hub.Now().UTC().Truncate(time.Microsecond)
	tokens := []hubapi.TokenResponse{
		{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")},
		{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")},
	}
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		for _, token := range tokens {
			hash := apikey.HashToken(token.Token)
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
				OrganizationID: f.Project.OrganizationID,
				ID:             token.ID,
				Name:           "Example conversation operator " + token.ID,
				Hash:           hash,
				Fingerprint:    hubapi.TokenFingerprint(hash),
				Scope:          string(hubapi.APIScopeOperator),
				NativeOnly:     true,
				Kind:           "service",
				ProjectAccess:  "selected",
				CreatedAt:      now,
				UpdatedAt:      now,
			}); err != nil {
				return err
			}
			if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{
				OrganizationID: f.Project.OrganizationID,
				TokenID:        token.ID,
				ProjectID:      f.Project.ID,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.Token = tokens[0].Token
	return apiConversationFixture{
		Native:  f,
		ownerID: tokens[0].ID,
		other:   tokens[1].Token,
		otherID: tokens[1].ID,
		objects: objects,
	}
}

type apiConversationCreateResponse struct {
	Conversation conversations.ConversationResource `json:"conversation"`
	Receipt      *conversation.Receipt              `json:"receipt"`
}

type apiConversationSnapshotResponse struct {
	Conversation conversations.ConversationResource          `json:"conversation"`
	Messages     []conversations.ConversationMessageResource `json:"messages"`
	Questions    []map[string]any                            `json:"questions"`
	Cursor       int64                                       `json:"cursor"`
	HasMore      bool                                        `json:"has_more"`
}

type apiConversationListResponse struct {
	Conversations []conversations.ConversationResource `json:"conversations"`
	NextCursor    *string                              `json:"next_cursor"`
}

type apiConversationLinkResponse struct {
	Conversation conversations.ConversationResource    `json:"conversation"`
	Issue        conversations.ConversationLinkedIssue `json:"issue"`
	Scheduling   struct {
		Lane        string `json:"lane"`
		RunnerBound bool   `json:"runner_bound"`
	} `json:"scheduling"`
}

func apiConversationCreateBody(body map[string]any) map[string]any {
	filled := make(map[string]any, len(body)+1)
	for name, value := range body {
		filled[name] = value
	}
	if _, named := filled["key"]; !named {
		filled["key"] = hubapi.NewID("cck")
	}
	return filled
}

func (f apiConversationFixture) create(t *testing.T, token string, body map[string]any) apiConversationCreateResponse {
	t.Helper()
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", token, apiConversationCreateBody(body))
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var created apiConversationCreateResponse
	hubfixture.Decode(t, response, &created)
	return created
}

func (f apiConversationFixture) command(t *testing.T, token, id string, command conversation.Command) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/conversations/"+id+"/commands", token, command)
}

func (f apiConversationFixture) snapshot(t *testing.T, token, id string) apiConversationSnapshotResponse {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+id, token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var snapshot apiConversationSnapshotResponse
	hubfixture.Decode(t, response, &snapshot)
	return snapshot
}

func (f apiConversationFixture) setExecution(t *testing.T, id string, execution conversation.Execution) {
	t.Helper()
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		record, err := writer.Conversation(t.Context(), f.Project.ID, id)
		if err != nil {
			return err
		}
		record.Execution, record.UpdatedAt = execution, f.Hub.Now()
		_, err = writer.UpdateConversation(t.Context(), record, record.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type noopConversationWake struct{}

func (noopConversationWake) Available() bool                { return false }
func (noopConversationWake) Wake(string)                    {}
func (noopConversationWake) Cancel(string) bool             { return false }
func (noopConversationWake) Hold(string) (func(), error)    { return func() {}, nil }
func (noopConversationWake) Stop()                          {}

func (f apiConversationFixture) conversationService() *conversations.ConversationService {
	service := &conversations.ConversationService{
		Config:      conversations.ConversationConfig{Enabled: true, ArchiveContents: f.objects},
		Store:       &conversations.ConversationStore{Contents: f.objects},
		Broker:      eventbroker.New("conversation"),
		Coordinator: noopConversationWake{},
		Controls:    noopConversationWake{},
	}
	service.Server = conversations.NewServer(conversations.Deps{
		Config: func() conversations.Config {
			return conversations.Config{
				TenantRepository: f.Hub.Repository,
				Now:              f.Hub.Config.Clock,
			}
		},
		Organization:  func() string { return string(f.Project.OrganizationID) },
		Conversations: func() *conversations.ConversationService { return service },
	})
	return service
}

func (f apiConversationFixture) settle(t *testing.T, id string) {
	t.Helper()
	var record conversationstore.Conversation
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		var err error
		record, err = writer.Conversation(t.Context(), f.Project.ID, id)
		if err != nil {
			return err
		}
		if !record.Execution.Status.Terminal() && record.Execution.Status != conversation.ExecutionIdle {
			record.Execution.Status = conversation.ExecutionCompleted
			record, err = writer.UpdateConversation(t.Context(), record, record.Revision)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	settled, err := f.conversationService().SettleIdleConversationPG(t.Context(), f.Project.OrganizationID, record, f.Hub.Now().Add(time.Hour), f.Hub.Now().Add(time.Hour))
	if err != nil || !settled {
		t.Fatalf("settle conversation: settled=%t err=%v", settled, err)
	}
}

func (f apiConversationFixture) link(t *testing.T, token, id, key string, share bool, title string) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/conversations/"+id+"/link", token, map[string]any{
		"key":           key,
		"share_history": share,
		"issue":         map[string]any{"title": title, "description": "From the chat" + hubfixture.IssueContractSections},
	})
}

func requireAPINativeError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) hubapi.NativeError {
	t.Helper()
	hubfixture.RequireStatus(t, response, status)
	var failure hubapi.NativeError
	hubfixture.Decode(t, response, &failure)
	if failure.Code != code {
		t.Fatalf("error code = %q, want %q: %s", failure.Code, code, response.Body.String())
	}
	return failure
}

type apiConversationLogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *apiConversationLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *apiConversationLogSink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *apiConversationLogSink) events(t *testing.T, name string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(s.text(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if record["msg"] == name {
			found = append(found, record)
		}
	}
	return found
}

func assertAPIArchiveGolden(t *testing.T, hot, archived []byte) {
	t.Helper()
	normalize := func(raw []byte) map[string]any {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		delete(result, "archive")
		delete(result, "generated_at")
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(encoded, &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if !reflect.DeepEqual(normalize(hot), normalize(archived)) {
		t.Fatalf("archived output differs\nhot: %s\narchive: %s", hot, archived)
	}
}

func apiTestTime(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
}

func TestConversationAPICreate(t *testing.T) {
	t.Parallel()
	var sink apiConversationLogSink
	f := newAPIConversationFixtureConfig(t, nil, hubfixture.Config{Logger: slog.New(slog.NewJSONHandler(&sink, nil))})
	t.Cleanup(func() {
		for _, secret := range []string{"Fix the login bug", "with details", f.Token} {
			if strings.Contains(sink.text(), secret) {
				t.Fatal("conversation logs contain private message content or an API credential")
			}
		}
	})
	tests := []struct {
		name      string
		body      map[string]any
		wantTitle string
		receipt   bool
	}{
		{name: "explicit title", body: map[string]any{"title": "  Plan the release  "}, wantTitle: "Plan the release"},
		{name: "derived title", body: map[string]any{"first_message": map[string]any{"key": "first", "text": "Fix the login bug\nwith details"}}, wantTitle: "Fix the login bug", receipt: true},
		{name: "derived title truncates", body: map[string]any{"first_message": map[string]any{"key": "first", "text": strings.Repeat("é", 100)}}, wantTitle: strings.Repeat("é", 80), receipt: true},
		{name: "default title", body: map[string]any{}, wantTitle: "New chat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			created := f.create(t, f.Token, tt.body)
			record := created.Conversation
			if record.Title != tt.wantTitle {
				t.Errorf("title = %q, want %q", record.Title, tt.wantTitle)
			}
			if !strings.HasPrefix(record.ID, "conv_") || record.Visibility != conversation.VisibilityPrivate || record.Status != conversation.StatusActive {
				t.Errorf("conversation = %#v", record)
			}
			if record.Owner.PrincipalID != f.ownerID || record.ProjectID != f.Project.ID || record.Execution.Status != conversation.ExecutionIdle {
				t.Errorf("owner/project/execution = %#v", record)
			}
			if !tt.receipt {
				if created.Receipt != nil {
					t.Fatalf("receipt = %#v, want none", created.Receipt)
				}
				return
			}
			if created.Receipt == nil {
				t.Fatal("receipt is missing")
			}
			if created.Receipt.Key != "first" || created.Receipt.Status != conversation.DeliverySaved || created.Receipt.Error != nil || created.Receipt.MessageID == "" {
				t.Fatalf("receipt = %#v", created.Receipt)
			}
			snapshot := f.snapshot(t, f.Token, record.ID)
			if len(snapshot.Messages) != 1 || snapshot.Messages[0].Kind != conversation.MessageText || snapshot.Messages[0].Role != conversation.RoleUser || snapshot.Messages[0].Delivery != conversation.DeliverySaved {
				t.Fatalf("messages = %#v", snapshot.Messages)
			}
			if snapshot.Cursor != snapshot.Conversation.EventSeq || snapshot.Cursor < 2 || record.LastMessageAt == nil {
				t.Fatalf("cursor = %d event_seq = %d last_message_at = %v", snapshot.Cursor, snapshot.Conversation.EventSeq, record.LastMessageAt)
			}
		})
	}
	t.Run("invalid body", func(t *testing.T) {
		response := f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", f.Token, map[string]any{"unexpected": true})
		hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
		response = f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", f.Token, map[string]any{"first_message": map[string]any{"key": "", "text": "x"}})
		requireAPINativeError(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestConversationAPIListVisibility(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	private := f.create(t, f.Token, map[string]any{"title": "Private plan"}).Conversation
	shared := f.create(t, f.Token, map[string]any{"title": "Shared release"}).Conversation
	linkedResponse := f.link(t, f.Token, shared.ID, "link-shared", true, "Release checklist")
	hubfixture.RequireStatus(t, linkedResponse, http.StatusOK)
	var linked apiConversationLinkResponse
	hubfixture.Decode(t, linkedResponse, &linked)
	shared = f.snapshot(t, f.Token, shared.ID).Conversation
	issue := f.Native.Create(t, "Runner session")
	now := f.Hub.Now()
	worker := conversations.ConversationRecord{
		ID:               conversation.NewConversationID(),
		OrganizationID:   f.Project.OrganizationID,
		ProjectID:        f.Project.ID,
		OwnerPrincipalID: f.ownerID,
		Origin:           conversations.ConversationOriginWorker,
		Title:            "Runner session",
		Visibility:       conversation.VisibilityShared,
		Status:           conversation.StatusActive,
		WorkItemID:       string(issue.WorkItemID),
		LinkedAt:         &now,
		Revision:         1,
		Preferences:      conversation.DefaultPreferences(),
		Execution:        conversation.Execution{Status: conversation.ExecutionWaitingForRunner, UpdatedAt: now},
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateConversation(t.Context(), conversations.ConversationRecordToStore(worker))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	list := func(token, path string) apiConversationListResponse {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, path, token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page apiConversationListResponse
		hubfixture.Decode(t, response, &page)
		return page
	}
	ids := func(page apiConversationListResponse) []string {
		var out []string
		for _, record := range page.Conversations {
			out = append(out, record.ID)
		}
		return out
	}
	organizationPath := "/api/v2/organizations/" + string(f.Project.OrganizationID) + "/conversations"
	tests := []struct {
		name  string
		token string
		path  string
		want  []string
	}{
		{name: "owner sees both newest first", token: f.Token, path: f.Base + "/conversations", want: []string{shared.ID, private.ID}},
		{name: "other sees only shared", token: f.other, path: f.Base + "/conversations", want: []string{shared.ID}},
		{name: "title filter", token: f.Token, path: f.Base + "/conversations?q=PLAN", want: []string{private.ID}},
		{name: "organization list", token: f.Token, path: organizationPath, want: []string{shared.ID, private.ID}},
		{name: "organization list other", token: f.other, path: organizationPath + "?q=release", want: []string{shared.ID}},
		{name: "project excludes worker search", token: f.Token, path: f.Base + "/conversations?q=Runner", want: nil},
		{name: "organization excludes worker search", token: f.Token, path: organizationPath + "?q=Runner", want: nil},
	}
	for _, record := range []struct {
		name   string
		id     string
		item   string
		origin string
	}{
		{"worker", worker.ID, worker.WorkItemID, conversations.ConversationOriginWorker},
		{"linked user", shared.ID, linked.Issue.ID, conversations.ConversationOriginUser},
	} {
		t.Run(record.name+" issue conversation remains accessible", func(t *testing.T) {
			for _, token := range []string{f.Token, f.other} {
				response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+record.item+"/conversation", token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var snapshot apiConversationSnapshotResponse
				hubfixture.Decode(t, response, &snapshot)
				if snapshot.Conversation.ID != record.id {
					t.Fatalf("issue conversation = %q, want %q", snapshot.Conversation.ID, record.id)
				}
				if snapshot.Conversation.Origin != record.origin {
					t.Fatalf("issue conversation origin = %q, want %q", snapshot.Conversation.Origin, record.origin)
				}
			}
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ids(list(tt.token, tt.path))
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("ids = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("pagination", func(t *testing.T) {
		first := list(f.Token, f.Base+"/conversations?limit=1")
		if len(first.Conversations) != 1 || first.NextCursor == nil || first.Conversations[0].ID != shared.ID {
			t.Fatalf("first page = %#v", first)
		}
		second := list(f.Token, f.Base+"/conversations?limit=1&cursor="+*first.NextCursor)
		if len(second.Conversations) != 1 || second.Conversations[0].ID != private.ID || second.NextCursor != nil {
			t.Fatalf("second page = %#v", second)
		}
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		if !strings.Contains(response.Body.String(), `"next_cursor":null`) {
			t.Fatalf("last page must carry a null cursor: %s", response.Body.String())
		}
		response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations?cursor=not-a-cursor", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
	})
	t.Run("private read is opaque", func(t *testing.T) {
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+private.ID, f.other, nil)
		requireAPINativeError(t, response, http.StatusNotFound, "not_found")
		response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+shared.ID, f.other, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/conv_missing", f.Token, nil)
		requireAPINativeError(t, response, http.StatusNotFound, "not_found")
	})
	t.Run("cross project", func(t *testing.T) {
		otherProject := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "chat-second")
		response := f.Hub.Request(t, http.MethodGet, otherProject.Base+"/conversations/"+shared.ID, otherProject.Token, nil)
		requireAPINativeError(t, response, http.StatusNotFound, "not_found")
		response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+shared.ID, otherProject.Token, nil)
		requireAPINativeError(t, response, http.StatusNotFound, "not_found")
		page := list(otherProject.Token, organizationPath)
		if len(page.Conversations) != 0 {
			t.Fatalf("organization list = %#v, want none", page.Conversations)
		}
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, "/api/v2/organizations/org_hidden/projects/prj_hidden/conversations", f.Token, nil), http.StatusUnauthorized)
	})
	t.Run("order by latest message before title edit", func(t *testing.T) {
		message := conversation.Command{Key: "list-order-message", Kind: conversation.CommandMessage, Text: "A newer message"}
		hubfixture.RequireStatus(t, f.command(t, f.Token, private.ID, message), http.StatusOK)
		title := f.Hub.Request(t, http.MethodPatch, f.Base+"/conversations/"+shared.ID, f.Token, map[string]string{"title": "Edited shared title"})
		hubfixture.RequireStatus(t, title, http.StatusOK)
		if got := ids(list(f.Token, f.Base+"/conversations")); strings.Join(got, ",") != private.ID+","+shared.ID {
			t.Fatalf("latest message did not take precedence over a title edit: %v", got)
		}
	})
	t.Run("settled filter", func(t *testing.T) {
		f.settle(t, private.ID)
		first := list(f.Token, f.Base+"/conversations?limit=1")
		if got := ids(first); strings.Join(got, ",") != shared.ID || first.NextCursor == nil {
			t.Fatalf("expected first page to contain the active conversation: %+v", first)
		}
		second := list(f.Token, f.Base+"/conversations?limit=1&cursor="+*first.NextCursor)
		if got := ids(second); strings.Join(got, ",") != private.ID || second.NextCursor != nil {
			t.Fatalf("expected final page to contain the settled conversation: %+v", second)
		}
		if got := ids(list(f.Token, f.Base+"/conversations")); strings.Join(got, ",") != shared.ID+","+private.ID {
			t.Fatalf("ids = %v, want the active conversation first", got)
		}
		if got := ids(list(f.Token, f.Base+"/conversations?settled=false")); strings.Join(got, ",") != shared.ID {
			t.Fatalf("settled=false ids = %v", got)
		}
		if got := ids(list(f.Token, f.Base+"/conversations?settled=true")); strings.Join(got, ",") != private.ID {
			t.Fatalf("settled=true ids = %v", got)
		}
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations?settled=maybe", f.Token, nil)
		requireAPINativeError(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestConversationAPIMessagesPagination(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	f := newAPIConversationFixture(t, &hubserver.ConversationConfig{Enabled: true, ArchiveContents: objects})
	record := f.create(t, f.Token, map[string]any{"title": "Paging"}).Conversation
	for index := range 5 {
		response := f.command(t, f.Token, record.ID, conversation.Command{Key: "m" + string(rune('a'+index)), Kind: conversation.CommandMessage, Text: "message " + string(rune('a'+index))})
		hubfixture.RequireStatus(t, response, http.StatusOK)
	}
	snapshot := f.snapshot(t, f.Token, record.ID)
	if len(snapshot.Messages) != 5 || snapshot.Messages[0].Seq != 1 || snapshot.Messages[4].Seq != 5 || snapshot.HasMore {
		t.Fatalf("messages = %#v has_more = %t", snapshot.Messages, snapshot.HasMore)
	}
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages?before=4&limit=2", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var page struct {
		Messages   []conversations.ConversationMessageResource `json:"messages"`
		NextCursor *string                                     `json:"next_cursor"`
	}
	hubfixture.Decode(t, response, &page)
	if len(page.Messages) != 2 || page.Messages[0].Seq != 2 || page.Messages[1].Seq != 3 || page.NextCursor == nil || *page.NextCursor != "2" {
		t.Fatalf("page = %#v next_cursor = %v", page.Messages, page.NextCursor)
	}
	response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages?before=2", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &page)
	if len(page.Messages) != 1 || page.Messages[0].Seq != 1 || page.NextCursor != nil {
		t.Fatalf("oldest page = %#v next_cursor = %v", page.Messages, page.NextCursor)
	}
	f.settle(t, record.ID)
	linked := f.link(t, f.Token, record.ID, "archive-shared", true, "Archived chat")
	hubfixture.RequireStatus(t, linked, http.StatusOK)
	paths := []string{"", "/messages?before=4&limit=2", "/messages?before=2", "/messages?limit=2"}
	hot := make([][]byte, len(paths))
	for i, path := range paths {
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+path, f.other, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		hot[i] = append([]byte(nil), response.Body.Bytes()...)
	}

	var stored []conversationstore.Message
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		messages, err := r.Messages(t.Context(), record.ID, 0, corestore.MaxPageSize)
		if err != nil {
			return err
		}
		stored = messages.Items
		for _, message := range stored {
			if message.Text != "" || message.ContentReference == "" {
				t.Fatalf("message payload has no object owner: %+v", message)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	messageCount := len(stored)
	fetches := 0
	objects.onIO = func() error { fetches++; return nil }
	for i, path := range paths {
		fetches = 0
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+path, f.other, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		assertAPIArchiveGolden(t, hot[i], response.Body.Bytes())
		want := []int{messageCount, 2, 1, 2}[i]
		if fetches != want {
			t.Fatalf("page %s object reads=%d want=%d", path, fetches, want)
		}
	}
	allObjects := objects.objects
	keys := map[int64]string{}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		for _, message := range stored {
			content, err := r.ConversationContent(t.Context(), message.ContentReference)
			if err != nil {
				return err
			}
			keys[message.Sequence] = content.Reference.Key
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, part := range []struct {
		before      string
		first, last int64
		want        int
		next        string
	}{
		{"", 4, int64(messageCount), messageCount - 3, "4"}, {"4", 1, 3, 3, ""}, {"1", 0, 0, 0, ""},
	} {
		objects.objects = map[string][]byte{}
		for seq, key := range keys {
			if seq >= part.first && seq <= part.last && part.want > 0 {
				objects.objects[key] = allObjects[key]
			}
		}
		fetches = 0
		query := "?limit=3"
		if part.before != "" {
			query += "&before=" + part.before
		}
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages"+query, f.other, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		hubfixture.Decode(t, response, &page)
		if len(page.Messages) != part.want {
			t.Fatalf("range page before=%s got=%d want=%d", part.before, len(page.Messages), part.want)
		}
		if (page.NextCursor == nil) != (part.next == "") || page.NextCursor != nil && *page.NextCursor != part.next {
			t.Fatalf("range cursor=%v want %s", page.NextCursor, part.next)
		}
		for _, message := range page.Messages {
			if message.Role == "user" && message.Text == "" {
				t.Fatal("message stub escaped the object reader")
			}
		}
		if fetches != part.want {
			t.Fatalf("range object reads=%d want %d", fetches, part.want)
		}
	}
	objects.objects = allObjects
	missingKey := keys[1]
	missing := objects.objects[missingKey]
	delete(objects.objects, missingKey)
	response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages?before=2", f.other, nil)
	hubfixture.RequireStatus(t, response, http.StatusInternalServerError)
	objects.objects[missingKey] = missing
	response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages?before=2", f.other, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &page)
	if len(page.Messages) != 1 || page.Messages[0].Text != "message a" {
		t.Fatalf("restored object page=%+v", page.Messages)
	}
	fetches = 0
	response = f.Hub.Request(t, http.MethodGet, f.Base+"/conversations/"+record.ID+"/messages?before=x", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
	if fetches != 0 {
		t.Fatalf("invalid cursor read %d objects", fetches)
	}
}

func TestConversationAPIAnswer(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	f := newAPIConversationFixture(t, &hubserver.ConversationConfig{Enabled: true, ArchiveContents: objects})
	record := f.create(t, f.Token, map[string]any{"title": "Questions"}).Conversation
	hubfixture.RequireStatus(t, f.link(t, f.Token, record.ID, "link", true, "Ask me"), http.StatusOK)
	convService := f.conversationService()
	readCtx := conversations.NewConversationArchiveReads(t.Context())
	storedRecord, err := convService.ReadPublicationConversation(readCtx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan := &conversations.ConversationPublicationPlan{
		Service:  convService,
		Record:   storedRecord,
		Original: storedRecord,
		Now:      convService.Server.Now(),
		Reads:    conversations.ConversationArchiveCache(readCtx),
	}
	execution := conversation.Execution{
		Status:       conversation.ExecutionWaitingInput,
		Owner:        conversation.Owner{AttemptID: "att_1", RunID: "run_1", TurnID: "turn_1"},
		Capabilities: conversation.Capabilities{Answer: true},
	}
	if err := plan.UpdateExecution(t.Context(), execution); err != nil {
		t.Fatal(err)
	}
	question := conversations.ConversationQuestionRecord{Question: conversation.Question{
		ID: conversation.NewQuestionID(), ConversationID: record.ID, Status: conversation.QuestionPending,
		Owner: execution.Owner, Prompts: []conversation.Prompt{{ID: "color", Question: "Which color?", Options: []conversation.Option{{Label: "red"}, {Label: "blue"}}}},
		CreatedAt: plan.Now, UpdatedAt: plan.Now,
	}}
	if err := plan.PrepareQuestion(t.Context(), question); err != nil {
		t.Fatal(err)
	}
	ctx := plan.Context(t.Context())
	if err := f.Hub.Repository.WriteTenant(ctx, f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := conversations.RegisterPreparedConversationObjects(ctx, w, f.Project.OrganizationID, plan.Prepared, plan.Now); err != nil {
			return err
		}
		linked, err := w.Conversation(ctx, f.Project.ID, record.ID)
		if err != nil {
			return err
		}
		linked.Execution, linked.UpdatedAt = execution, plan.Now
		if _, err := w.UpdateConversation(ctx, linked, linked.Revision); err != nil {
			return err
		}
		return w.UpsertQuestion(ctx, conversationstore.Question{OrganizationID: f.Project.OrganizationID, ConversationID: record.ID, Question: question.Question})
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := f.snapshot(t, f.Token, record.ID)
	if len(snapshot.Questions) != 1 || snapshot.Questions[0]["id"] != question.ID {
		t.Fatalf("pending questions = %#v", snapshot.Questions)
	}
	tests := []struct {
		name    string
		command conversation.Command
		status  int
		code    string
	}{
		{name: "wrong prompt", command: conversation.Command{Key: "a1", Kind: conversation.CommandAnswer, QuestionID: question.ID, Answers: map[string][]string{"size": {"big"}}}, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "stale attempt", command: conversation.Command{Key: "a2", Kind: conversation.CommandAnswer, QuestionID: question.ID, Answers: map[string][]string{"color": {"red"}}, Expected: conversation.Expected{AttemptID: "att_old"}}, status: http.StatusConflict, code: "stale_execution"},
		{name: "accepted", command: conversation.Command{Key: "a3", Kind: conversation.CommandAnswer, QuestionID: question.ID, Answers: map[string][]string{"color": {"red"}}, Expected: conversation.Expected{AttemptID: "att_1"}}, status: http.StatusOK},
		{name: "second answer", command: conversation.Command{Key: "a4", Kind: conversation.CommandAnswer, QuestionID: question.ID, Answers: map[string][]string{"color": {"blue"}}}, status: http.StatusConflict, code: "question_already_answered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := objects.publications
			response := f.command(t, f.Token, record.ID, tt.command)
			if tt.code != "" {
				requireAPINativeError(t, response, tt.status, tt.code)
				if objects.publications != before {
					t.Errorf("rejected answer published %d objects", objects.publications-before)
				}
				return
			}
			hubfixture.RequireStatus(t, response, tt.status)
			var receipt conversation.Receipt
			hubfixture.Decode(t, response, &receipt)
			if receipt.Status != conversation.DeliveryQueued || receipt.QuestionID != question.ID || receipt.MessageID == "" {
				t.Fatalf("receipt = %#v", receipt)
			}
		})
	}
	snapshot = f.snapshot(t, f.Token, record.ID)
	var answer *conversations.ConversationMessageResource
	for index := range snapshot.Messages {
		if snapshot.Messages[index].Kind == conversation.MessageAnswer {
			answer = &snapshot.Messages[index]
		}
	}
	if answer == nil || answer.Text != "Answered: red" || answer.Delivery != conversation.DeliveryQueued || answer.AttemptID == nil || *answer.AttemptID != "att_1" {
		t.Fatalf("answer message = %#v", answer)
	}
	if len(snapshot.Questions) != 1 || snapshot.Questions[0]["status"] != string(conversation.QuestionSending) || snapshot.Questions[0]["answered_by"] != f.ownerID {
		t.Fatalf("question = %#v", snapshot.Questions)
	}
}

func TestConversationAPILink(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	var sink apiConversationLogSink
	dispatches := 0
	var wantProject tracker.ProjectID
	f := newAPIConversationFixtureConfig(t, &hubserver.ConversationConfig{Enabled: true, ControlQueueSize: 3, ArchiveContents: objects}, hubfixture.Config{
		Logger: slog.New(slog.NewJSONHandler(&sink, nil)),
		ConversationDispatch: apiConversationDispatchFunc(func(_ context.Context, _ tenantstore.Writer, project tracker.ProjectID, item string, _ leasestore.Fence, _ time.Time) error {
			if project != wantProject || item == "" {
				t.Fatalf("dispatch scope: project=%s item=%s", project, item)
			}
			dispatches++
			return nil
		}),
	})
	wantProject = f.Project.ID

	record := f.create(t, f.Token, map[string]any{"title": "Ship it", "first_message": map[string]any{"key": "first", "text": "Please ship the release"}}).Conversation
	t.Run("requires share_history", func(t *testing.T) {
		response := f.link(t, f.Token, record.ID, "no-share", false, "Ship the release")
		requireAPINativeError(t, response, http.StatusUnprocessableEntity, "share_history_required")
		before := objects.publications
		response = f.Hub.Request(t, http.MethodPost, f.Base+"/conversations/"+record.ID+"/link", f.Token, map[string]any{"key": "no-title", "share_history": true, "issue": map[string]any{"title": " "}})
		requireAPINativeError(t, response, http.StatusUnprocessableEntity, "invalid_request")
		if objects.publications != before {
			t.Fatalf("rejected handoff published %d objects; want 0", objects.publications-before)
		}
	})
	var linked apiConversationLinkResponse
	t.Run("links and shares", func(t *testing.T) {
		response := f.link(t, f.Token, record.ID, "link", true, "Ship the release")
		hubfixture.RequireStatus(t, response, http.StatusOK)
		hubfixture.Decode(t, response, &linked)
		if linked.Conversation.Visibility != conversation.VisibilityShared || linked.Conversation.WorkItemID == nil || *linked.Conversation.WorkItemID != string(linked.Issue.WorkItemID) || linked.Conversation.LinkedAt == nil {
			t.Fatalf("conversation = %#v", linked.Conversation)
		}
		if linked.Conversation.Execution.Status != conversation.ExecutionWaitingForRunner || linked.Scheduling.Lane != "Todo" || linked.Scheduling.RunnerBound {
			t.Fatalf("execution = %#v scheduling = %#v", linked.Conversation.Execution, linked.Scheduling)
		}
		if linked.Issue.Title != "Ship the release" || !strings.Contains(linked.Issue.Body, "Conversation: "+record.ID) || linked.Issue.State != "Todo" {
			t.Fatalf("issue = %#v", linked.Issue)
		}
		if linked.Issue.ID != string(linked.Issue.WorkItemID) || linked.Issue.Identifier != f.Project.Name+"#1" {
			t.Fatalf("issue identity = %q %q", linked.Issue.ID, linked.Issue.Identifier)
		}
		var audience int
		if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_audience_events WHERE organization_id=$1 AND conversation_id=$2 AND from_visibility='private' AND to_visibility='shared' AND actor_principal_id=$3", f.Project.OrganizationID, record.ID, f.ownerID).Scan(&audience); err != nil {
			t.Fatal(err)
		}
		if audience != 1 {
			t.Fatalf("audience events = %d, want 1", audience)
		}
		snapshot := f.snapshot(t, f.other, record.ID)
		last := snapshot.Messages[len(snapshot.Messages)-1]
		if last.Role != conversation.RoleSystem || last.Kind != conversation.MessageStatus || !strings.Contains(last.Text, "Ship the release") {
			t.Fatalf("status message = %#v", last)
		}
		replay := f.link(t, f.Token, record.ID, "link", true, "Ship the release")
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if replay.Body.String() != response.Body.String() {
			t.Fatalf("replay = %s, want %s", replay.Body.String(), response.Body.String())
		}
	})
	t.Run("second link conflicts", func(t *testing.T) {
		response := f.link(t, f.Token, record.ID, "again", true, "Another issue")
		failure := requireAPINativeError(t, response, http.StatusConflict, "conversation_already_linked")
		if failure.Details["existing_conversation_id"] != record.ID {
			t.Fatalf("details = %#v", failure.Details)
		}
		var issues int
		if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM issues i WHERE i.organization_id=$1 AND i.project_id=$2",
			f.Project.OrganizationID, f.Project.ID).Scan(&issues); err != nil {
			t.Fatal(err)
		}
		if issues != 1 {
			t.Fatalf("issues = %d, want 1 (no issue created by a rejected link)", issues)
		}
	})
	t.Run("linked message queues", func(t *testing.T) {
		const queuedText = "Private queued text sentinel"
		const staleText = "Private stale text sentinel"
		const overflowText = "Private overflow text sentinel"
		response := f.command(t, f.Token, record.ID, conversation.Command{Key: "q1", Kind: conversation.CommandMessage, Text: queuedText})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var receipt conversation.Receipt
		hubfixture.Decode(t, response, &receipt)
		if receipt.Status != conversation.DeliveryQueued {
			t.Fatalf("receipt = %#v", receipt)
		}
		response = f.command(t, f.Token, record.ID, conversation.Command{Key: "q-stale", Kind: conversation.CommandMessage, Text: staleText, Expected: conversation.Expected{AttemptID: "att_none"}})
		requireAPINativeError(t, response, http.StatusConflict, "stale_execution")
		response = f.command(t, f.Token, record.ID, conversation.Command{Key: "q2", Kind: conversation.CommandMessage, Text: "And tests"})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		response = f.command(t, f.Token, record.ID, conversation.Command{Key: "q3", Kind: conversation.CommandMessage, Text: overflowText})
		requireAPINativeError(t, response, http.StatusServiceUnavailable, "queue_full")
		for _, event := range []string{"conversation.receipt", "API request refused", "conversation.queue_full"} {
			if len(sink.events(t, event)) == 0 {
				t.Errorf("command did not log %s", event)
			}
		}
		logs := sink.text()
		for _, private := range []string{queuedText, staleText, overflowText} {
			if strings.Contains(logs, private) {
				t.Error("conversation command logs contain private message text")
			}
		}
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			_, found, err := r.Command(t.Context(), record.ID, "q3")
			if err == nil && found {
				t.Fatal("queue_full must not persist the command")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}

		response = f.command(t, f.other, record.ID, conversation.Command{Key: "cancel", Kind: conversation.CommandCancel})
		requireAPINativeError(t, response, http.StatusUnprocessableEntity, "unsupported_control")
	})
	t.Run("continue records intent", func(t *testing.T) {
		response := f.command(t, f.Token, record.ID, conversation.Command{Key: "cont", Kind: conversation.CommandContinue})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var receipt conversation.Receipt
		hubfixture.Decode(t, response, &receipt)
		if receipt.Status != conversation.DeliverySaved || receipt.MessageID == "" {
			t.Fatalf("receipt = %#v", receipt)
		}
		replay := f.command(t, f.Token, record.ID, conversation.Command{Key: "cont", Kind: conversation.CommandContinue})
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if replay.Body.String() != response.Body.String() || dispatches != 1 {
			t.Fatalf("continue replay=%s dispatches=%d", replay.Body.String(), dispatches)
		}

		snapshot := f.snapshot(t, f.Token, record.ID)
		if snapshot.Conversation.Execution.Status != conversation.ExecutionWaitingForRunner {
			t.Fatalf("execution = %#v", snapshot.Conversation.Execution)
		}
	})
	t.Run("private conversation of another principal is opaque", func(t *testing.T) {
		second := f.create(t, f.Token, map[string]any{"title": "Second"}).Conversation
		response := f.link(t, f.other, second.ID, "other-link", true, "Other")
		requireAPINativeError(t, response, http.StatusNotFound, "not_found")
	})
}

func TestConversationAPIPatchAndSettle(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	record := f.create(t, f.Token, map[string]any{"title": "Rename me"}).Conversation
	path := f.Base + "/conversations/" + record.ID
	tests := []struct {
		name   string
		token  string
		method string
		path   string
		body   any
		status int
		code   string
	}{
		{name: "rename", token: f.Token, method: http.MethodPatch, path: path, body: map[string]any{"title": " Renamed "}, status: http.StatusOK},
		{name: "rename empty", token: f.Token, method: http.MethodPatch, path: path, body: map[string]any{"title": "  "}, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "rename too long", token: f.Token, method: http.MethodPatch, path: path, body: map[string]any{"title": strings.Repeat("x", 201)}, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "rename by other is opaque", token: f.other, method: http.MethodPatch, path: path, body: map[string]any{"title": "Nope"}, status: http.StatusNotFound, code: "not_found"},
		{name: "empty patch", token: f.Token, method: http.MethodPatch, path: path, body: map[string]any{}, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "unarchive is gone", token: f.Token, method: http.MethodPost, path: path + "/unarchive", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := f.Hub.Request(t, tt.method, tt.path, tt.token, tt.body)
			if tt.code != "" {
				requireAPINativeError(t, response, tt.status, tt.code)
				return
			}
			if response.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, tt.status, response.Body.String())
			}
			if tt.status != http.StatusOK {
				return
			}
			var updated conversations.ConversationResource
			hubfixture.Decode(t, response, &updated)
			switch tt.name {
			case "rename":
				if updated.Title != "Renamed" || updated.Revision != record.Revision+1 {
					t.Fatalf("updated = %#v", updated)
				}
			}
		})
	}
}

func TestConversationAPILinkedWorkItem(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	record := f.create(t, f.Token, map[string]any{"title": "Ship it"}).Conversation
	if record.WorkItem != nil {
		t.Fatalf("an unlinked conversation must report work_item null, got %#v", record.WorkItem)
	}
	execution := record.Execution
	if execution.AttemptID != nil || execution.RunID != nil || execution.RunnerID != nil || execution.ThreadID != nil || execution.TurnID != nil {
		t.Fatalf("empty owner identifiers must project as null, got %#v", execution)
	}
	response := f.link(t, f.Token, record.ID, "link", true, "Ship the release")
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var linked apiConversationLinkResponse
	hubfixture.Decode(t, response, &linked)
	want := conversations.ConversationWorkItemResource{
		ID: string(linked.Issue.WorkItemID), Identifier: f.Project.Name + "#1", Title: "Ship the release", Lane: "Todo",
	}
	if linked.Conversation.WorkItem == nil || *linked.Conversation.WorkItem != want {
		t.Fatalf("work item = %#v, want %#v", linked.Conversation.WorkItem, want)
	}
	snapshot := f.snapshot(t, f.other, record.ID)
	if snapshot.Conversation.WorkItem == nil || *snapshot.Conversation.WorkItem != want {
		t.Fatalf("snapshot work item = %#v, want %#v", snapshot.Conversation.WorkItem, want)
	}
	metadata := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+linked.Issue.ID+"/conversation?metadata=true", f.Token, nil)
	hubfixture.RequireStatus(t, metadata, http.StatusOK)
	var header apiConversationSnapshotResponse
	hubfixture.Decode(t, metadata, &header)
	if header.Conversation.ID != record.ID || len(header.Messages) != 0 {
		t.Fatalf("metadata lookup returned the wrong conversation or included messages: %+v", header)
	}
	t.Run("issue result survives reload", func(t *testing.T) {
		last := snapshot.Messages[len(snapshot.Messages)-1]
		if last.Role != conversation.RoleSystem || last.Kind != conversation.MessageStatus || !strings.Contains(last.Text, "Ship the release") {
			t.Fatalf("status message = %#v", last)
		}
		data, ok := last.Data.(map[string]any)
		if !ok {
			t.Fatalf("message data = %#v", last.Data)
		}
		issue, ok := data["issue"].(map[string]any)
		if !ok {
			t.Fatalf("issue result = %#v", data)
		}
		for key, expected := range map[string]any{
			"id": want.ID, "identifier": want.Identifier, "title": want.Title,
			"state": want.Lane, "lane": want.Lane, "runner_bound": false,
		} {
			if issue[key] != expected {
				t.Errorf("issue result %s = %#v, want %#v", key, issue[key], expected)
			}
		}
		if len(issue) != 6 {
			t.Errorf("issue result = %#v, want exactly the six contract fields", issue)
		}
	})
	t.Run("a different key on a linked conversation conflicts", func(t *testing.T) {
		failure := requireAPINativeError(t, f.link(t, f.Token, record.ID, "relink", true, "Another issue"), http.StatusConflict, "conversation_already_linked")
		if failure.Details["existing_conversation_id"] != record.ID {
			t.Fatalf("details = %#v", failure.Details)
		}
	})
	t.Run("the same key and payload replays the stored result", func(t *testing.T) {
		replay := f.link(t, f.Token, record.ID, "link", true, "Ship the release")
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if replay.Body.String() != response.Body.String() {
			t.Fatalf("replay = %s, want %s", replay.Body.String(), response.Body.String())
		}
	})
	t.Run("a priority is the numeric rank", func(t *testing.T) {
		second := f.create(t, f.Token, map[string]any{"title": "Priority"}).Conversation
		link := func(key string, priority any) *httptest.ResponseRecorder {
			return f.Hub.Request(t, http.MethodPost, f.Base+"/conversations/"+second.ID+"/link", f.Token, map[string]any{
				"key": key, "share_history": true, "issue": map[string]any{"title": "Ranked", "description": "From the chat" + hubfixture.IssueContractSections, "priority": priority},
			})
		}
		requireAPINativeError(t, link("named", "High"), http.StatusUnprocessableEntity, "invalid_request")
		hubfixture.RequireStatus(t, link("ranked", "1"), http.StatusOK)
	})
	t.Run("a stale control reports both attempts", func(t *testing.T) {
		response := f.command(t, f.Token, record.ID, conversation.Command{Key: "steer", Kind: conversation.CommandMessage, Text: "Steer", Expected: conversation.Expected{AttemptID: "att_gone"}})
		failure := requireAPINativeError(t, response, http.StatusConflict, "stale_execution")
		if failure.Details["expected_attempt_id"] != "att_gone" || failure.Details["current_attempt_id"] != nil {
			t.Fatalf("details = %#v", failure.Details)
		}
	})
}

func TestConversationMessageCount(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	created := f.create(t, f.Token, map[string]any{"title": "Counted"})
	id := created.Conversation.ID
	if created.Conversation.MessageCount != 0 {
		t.Fatalf("message_count on a fresh conversation = %d, want 0", created.Conversation.MessageCount)
	}
	hubfixture.RequireStatus(t, f.link(t, f.Token, id, "link", true, "Count me"), http.StatusOK)
	for _, key := range []string{"c-1", "c-2", "c-3"} {
		hubfixture.RequireStatus(t, f.command(t, f.Token, id, conversation.Command{Key: key, Kind: conversation.CommandMessage, Text: "Steer " + key}), http.StatusOK)
	}

	snapshot := f.snapshot(t, f.Token, id)
	if got := int64(len(snapshot.Messages)); snapshot.Conversation.MessageCount != got {
		t.Fatalf("message_count = %d, want the %d stored messages", snapshot.Conversation.MessageCount, got)
	}
	if snapshot.Conversation.MessageCount != 4 {
		t.Fatalf("message_count = %d, want 4 (one link status and three commands)", snapshot.Conversation.MessageCount)
	}

	response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var page apiConversationListResponse
	hubfixture.Decode(t, response, &page)
	if len(page.Conversations) != 1 || page.Conversations[0].MessageCount != 4 {
		t.Fatalf("listed conversations = %#v, want one with message_count 4", page.Conversations)
	}
}

func TestConversationCreateIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	body := map[string]any{"key": "create-1", "title": "Idempotent", "first_message": map[string]any{"key": "first-1", "text": "Where does the renewal happen?"}}
	first := f.create(t, f.Token, body)
	if first.Receipt == nil || first.Receipt.Key != "first-1" {
		t.Fatalf("receipt = %#v, want the first message key", first.Receipt)
	}

	t.Run("a retry returns the stored response", func(t *testing.T) {
		replay := f.create(t, f.Token, body)
		if replay.Conversation.ID != first.Conversation.ID {
			t.Fatalf("replayed id = %q, want %q", replay.Conversation.ID, first.Conversation.ID)
		}
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			page, err := r.Conversations(t.Context(), conversationstore.ConversationQuery{ProjectID: f.Project.ID, PrincipalID: f.ownerID, Limit: 2})
			if err != nil {
				return err
			}
			if len(page.Items) != 1 || page.Next != "" || page.Items[0].ID != first.Conversation.ID {
				t.Fatalf("conversations=%+v, want exactly the original conversation", page)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a different payload conflicts", func(t *testing.T) {
		changed := map[string]any{"key": "create-1", "title": "Something else"}
		requireAPINativeError(t, f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", f.Token, changed), http.StatusConflict, "idempotency_conflict")
	})

	t.Run("another actor may reuse the key", func(t *testing.T) {
		other := f.create(t, f.other, body)
		if other.Conversation.ID == first.Conversation.ID {
			t.Fatal("the key is scoped to the actor; another actor must get its own conversation")
		}
	})

	t.Run("a missing key is refused", func(t *testing.T) {
		requireAPINativeError(t, f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", f.Token, map[string]any{"title": "No key"}), http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestConversationContinueRequiresExpectedAttempt(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	record := f.create(t, f.Token, map[string]any{"title": "Continue"}).Conversation
	hubfixture.RequireStatus(t, f.link(t, f.Token, record.ID, "link", true, "Continue me"), http.StatusOK)

	t.Run("null is accepted before any attempt", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.command(t, f.Token, record.ID, conversation.Command{Key: "continue-1", Kind: conversation.CommandContinue}), http.StatusOK)
	})

	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RecordStart(t.Context(), "att_past", record.ID, f.Hub.Now())
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("null is refused once an attempt existed", func(t *testing.T) {
		failure := requireAPINativeError(t, f.command(t, f.Token, record.ID, conversation.Command{Key: "continue-2", Kind: conversation.CommandContinue}), http.StatusUnprocessableEntity, "invalid_request")
		if !strings.Contains(failure.Message, "expected.attempt_id") {
			t.Fatalf("message = %q, want it to name expected.attempt_id", failure.Message)
		}
	})

	t.Run("a stale attempt is a stale execution, not a validation failure", func(t *testing.T) {
		requireAPINativeError(t, f.command(t, f.Token, record.ID, conversation.Command{Key: "continue-3", Kind: conversation.CommandContinue, Expected: conversation.Expected{AttemptID: "att_past"}}), http.StatusConflict, "stale_execution")
	})

	t.Run("null is refused while an attempt owns the conversation", func(t *testing.T) {
		owned := f.create(t, f.Token, map[string]any{"title": "Owned"}).Conversation
		hubfixture.RequireStatus(t, f.link(t, f.Token, owned.ID, "link-owned", true, "Owned"), http.StatusOK)
		f.setExecution(t, owned.ID, conversation.Execution{Owner: conversation.Owner{AttemptID: "att_live"}, Status: conversation.ExecutionCompleted, UpdatedAt: f.Hub.Now()})
		requireAPINativeError(t, f.command(t, f.Token, owned.ID, conversation.Command{Key: "continue-4", Kind: conversation.CommandContinue}), http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestConversationListFiltersInSQL(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	for _, title := range []string{"Renewal under load", "100% of the lease", "renewal x lease", "unrelated"} {
		f.create(t, f.Token, map[string]any{"title": title})
	}

	list := func(t *testing.T, query string) []string {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/conversations"+query, f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page apiConversationListResponse
		hubfixture.Decode(t, response, &page)
		titles := make([]string, 0, len(page.Conversations))
		for _, record := range page.Conversations {
			titles = append(titles, record.Title)
		}
		return titles
	}

	tests := []struct {
		name  string
		query string
		want  int
	}{
		{name: "case insensitive substring", query: "?q=renewal", want: 2},
		{name: "percent is a literal", query: "?q=100%25", want: 1},
		{name: "underscore is a literal", query: "?q=renewal_under", want: 0},
		{name: "no match", query: "?q=nothing-here", want: 0},
		{name: "no filter", query: "", want: 4},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := list(t, test.query); len(got) != test.want {
				t.Fatalf("titles = %v, want %d", got, test.want)
			}
		})
	}

	t.Run("the organization listing is limited to readable projects", func(t *testing.T) {
		other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "chat-elsewhere")
		record := conversations.ConversationRecord{
			ID:               conversation.NewConversationID(),
			OrganizationID:   other.Project.OrganizationID,
			ProjectID:        other.Project.ID,
			OwnerPrincipalID: f.ownerID,
			Title:            "Elsewhere",
			Visibility:       conversation.VisibilityShared,
			Status:           conversation.StatusActive,
			Execution:        conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: apiTestTime(t)},
			CreatedAt:        apiTestTime(t),
			UpdatedAt:        apiTestTime(t),
		}
		record.Origin, record.Revision, record.Preferences = conversations.ConversationOriginUser, 1, conversation.DefaultPreferences()
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.CreateConversation(t.Context(), conversations.ConversationRecordToStore(record))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		response := f.Hub.Request(t, http.MethodGet, "/api/v2/organizations/"+string(f.Project.OrganizationID)+"/conversations", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page apiConversationListResponse
		hubfixture.Decode(t, response, &page)
		for _, listed := range page.Conversations {
			if listed.ProjectID == other.Project.ID {
				t.Fatalf("listed a conversation in a project without a grant: %#v", listed)
			}
		}
	})
}

func TestConversationLinkQueuesSavedMessages(t *testing.T) {
	t.Parallel()
	f := newAPIConversationFixture(t, nil)
	created := f.create(t, f.Token, map[string]any{"first_message": map[string]any{"key": "first", "text": "Fix the renewal"}})
	id := created.Conversation.ID
	if created.Receipt == nil || created.Receipt.Status != conversation.DeliverySaved {
		t.Fatalf("receipt = %#v, want saved", created.Receipt)
	}
	hubfixture.RequireStatus(t, f.link(t, f.Token, id, "link", true, "Fix the renewal"), http.StatusOK)
	snapshot := f.snapshot(t, f.Token, id)
	var first *conversations.ConversationMessageResource
	for i := range snapshot.Messages {
		if snapshot.Messages[i].ID == created.Receipt.MessageID {
			first = &snapshot.Messages[i]
		}
	}
	if first == nil || first.Delivery != conversation.DeliveryQueued {
		t.Fatalf("first message after link = %#v, want queued", first)
	}
}

func TestHostedConversationRemovalAuthorization(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"archive", "delete"} {
		t.Run(action, func(t *testing.T) {
			h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
				cfg.Conversation = &hubserver.ConversationConfig{
					Enabled:         true,
					ArchiveContents: &conversationContentFixture{},
				}
			})
			owner := h.User(t, "removal-owner", "owner", "owner@example.test", "write", "")
			viewer := h.User(t, "removal-viewer", "viewer", "viewer@example.test", "read", "")
			outsiderIdentity := h.Identity("user_removal-outsider", "outsider@example.test", "workos_org_other", "")
			outsiderIdentity.Hosted.SessionID = "session_removal-outsider"
			outsider := hubfixture.HostedUser{Identity: outsiderIdentity, Token: h.Session(t, outsiderIdentity)}
			h.Grant(t, owner, h.Project, true, true)
			h.Grant(t, viewer, h.Project, true, false)

			createResp := h.Request(t, owner, http.MethodPost, h.Base+"/conversations", map[string]any{
				"key":           "removal-auth",
				"title":         "Removal auth",
				"first_message": map[string]any{"key": "first", "text": "Keep this history"},
			})
			hubfixture.RequireStatus(t, createResp, http.StatusCreated)
			var created apiConversationCreateResponse
			hubfixture.Decode(t, createResp, &created)
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				row, err := w.Conversation(t.Context(), h.Project, created.Conversation.ID)
				if err != nil {
					return err
				}
				row.Visibility = conversation.VisibilityShared
				_, err = w.UpdateConversation(t.Context(), row, row.Revision)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			path := h.Base + "/conversations/" + created.Conversation.ID
			method := http.MethodDelete
			if action == "archive" {
				method = http.MethodPost
				path += "/archive"
			}
			hubfixture.RequireStatus(t, h.Request(t, viewer, method, path, nil), http.StatusForbidden)
			hubfixture.RequireStatus(t, h.Request(t, outsider, method, path, nil), http.StatusForbidden)
			getResp := h.Request(t, owner, http.MethodGet, h.Base+"/conversations/"+created.Conversation.ID, nil)
			hubfixture.RequireStatus(t, getResp, http.StatusOK)
			var snapshot apiConversationSnapshotResponse
			hubfixture.Decode(t, getResp, &snapshot)
			if snapshot.Conversation.Archived || len(snapshot.Messages) == 0 {
				t.Fatal("unauthorized removal changed conversation history")
			}
		})
	}
}
