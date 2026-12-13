package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

// conversationAPIFixture is a token-authenticated hub with the conversation
// product enabled. The coordinator stays the no-op stub, so unlinked
// messages report coordinator_unavailable.
type conversationAPIFixture struct {
	nativeFixture
	ownerID string
	other   string
	otherID string
}

type conversationDispatchRequestFunc func(context.Context, tenantstore.Writer, tracker.ProjectID, string, leasestore.Fence, time.Time) error

func (f conversationDispatchRequestFunc) RequestDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	return f(ctx, writer, project, item, fence, at)
}

func newConversationAPIFixture(t *testing.T, cfg *ConversationConfig, clocks ...func() time.Time) conversationAPIFixture {
	t.Helper()
	config := Config{}
	if len(clocks) > 0 {
		config.Clock = clocks[0]
	}
	return newConversationAPIFixtureConfig(t, cfg, config)
}

func newConversationAPIFixtureConfig(t *testing.T, cfg *ConversationConfig, config Config) conversationAPIFixture {
	t.Helper()
	if cfg == nil {
		cfg = &ConversationConfig{Enabled: true}
	}
	if cfg.ArchiveContents == nil {
		cfg.ArchiveContents = &conversationContentFixture{}
	}
	config.Conversation = cfg
	f := newDefaultNativeFixture(t, config)
	f.service.registerConversationRoutes(f.service.echo)
	now := f.service.config.Clock().UTC().Truncate(time.Microsecond)
	tokens := []hubapi.TokenResponse{{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}, {ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		for _, token := range tokens {
			hash := apikey.HashToken(token.Token)
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.project.OrganizationID, ID: token.ID, Name: "Example conversation operator " + token.ID, Hash: hash, Fingerprint: hubapi.TokenFingerprint(hash), Scope: string(hubapi.APIScopeOperator), NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
			if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.project.OrganizationID, TokenID: token.ID, ProjectID: f.project.ID}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens {
		credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(token.Token), "", "")
		if err != nil || credential.ID != token.ID {
			t.Fatalf("conversation credential status=%d id=%s error=%v", status, credential.ID, err)
		}
	}
	f.token = tokens[0].Token
	return conversationAPIFixture{nativeFixture: f, ownerID: tokens[0].ID, other: tokens[1].Token, otherID: tokens[1].ID}
}

type conversationCreateResponse struct {
	Conversation conversationResource  `json:"conversation"`
	Receipt      *conversation.Receipt `json:"receipt"`
}

type conversationSnapshotResponse struct {
	Conversation conversationResource          `json:"conversation"`
	Messages     []conversationMessageResource `json:"messages"`
	Questions    []map[string]any              `json:"questions"`
	Cursor       int64                         `json:"cursor"`
	HasMore      bool                          `json:"has_more"`
}

type conversationListResponse struct {
	Conversations []conversationResource `json:"conversations"`
	NextCursor    *string                `json:"next_cursor"`
}

type conversationLinkResponse struct {
	Conversation conversationResource    `json:"conversation"`
	Issue        conversationLinkedIssue `json:"issue"`
	Scheduling   struct {
		Lane        string `json:"lane"`
		RunnerBound bool   `json:"runner_bound"`
	} `json:"scheduling"`
}

func (f conversationAPIFixture) create(t *testing.T, token string, body map[string]any) conversationCreateResponse {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", token, conversationCreateBody(body))
	requireNativeStatus(t, response, http.StatusCreated)
	var created conversationCreateResponse
	decodeHubResponse(t, response, &created)
	return created
}

// conversationCreateBody fills the top-level idempotency key creation
// requires unless the test names one itself. Every
// call gets a fresh key: the key is scoped to the actor and the route, so a
// reused one would replay the first conversation.
func conversationCreateBody(body map[string]any) map[string]any {
	filled := make(map[string]any, len(body)+1)
	for name, value := range body {
		filled[name] = value
	}
	if _, named := filled["key"]; !named {
		filled["key"] = hubapi.NewID("cck")
	}
	return filled
}

func (f conversationAPIFixture) command(t *testing.T, token, id string, command conversation.Command) *httptest.ResponseRecorder {
	t.Helper()
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations/"+id+"/commands", token, command)
}

func (f conversationAPIFixture) snapshot(t *testing.T, token, id string) conversationSnapshotResponse {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/conversations/"+id, token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var snapshot conversationSnapshotResponse
	decodeHubResponse(t, response, &snapshot)
	return snapshot
}

func (f conversationAPIFixture) setExecution(t *testing.T, id string, execution conversation.Execution) {
	t.Helper()
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		record, err := writer.Conversation(t.Context(), f.project.ID, id)
		if err != nil {
			return err
		}
		record.Execution, record.UpdatedAt = execution, f.service.config.Clock()
		_, err = writer.UpdateConversation(t.Context(), record, record.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}

}

// settle runs the settle sweep against one conversation with a window that
// is already over, so the test does not have to wait a day. The sweep only
// settles a finished or idle conversation, so an execution still waiting for
// a runner is finished first.
func (f conversationAPIFixture) settle(t *testing.T, id string) {
	t.Helper()
	var record conversationstore.Conversation
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		var err error
		record, err = writer.Conversation(t.Context(), f.project.ID, id)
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
	settled, err := f.service.conversations.SettleIdleConversationPG(t.Context(), f.project.OrganizationID, record, f.service.config.Clock().Add(time.Hour), f.service.config.Clock().Add(time.Hour))
	if err != nil || !settled {
		t.Fatalf("settle conversation: settled=%t err=%v", settled, err)
	}

}

func (f conversationAPIFixture) link(t *testing.T, token, id, key string, share bool, title string) *httptest.ResponseRecorder {
	t.Helper()
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations/"+id+"/link", token, map[string]any{
		"key": key, "share_history": share, "issue": map[string]any{"title": title, "description": "From the chat" + issueContractTestSections},
	})
}

func decodeNativeError(t *testing.T, response *httptest.ResponseRecorder) hubapi.NativeError {
	t.Helper()
	var failure hubapi.NativeError
	decodeHubResponse(t, response, &failure)
	return failure
}

func requireNativeError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) hubapi.NativeError {
	t.Helper()
	requireNativeStatus(t, response, status)
	failure := decodeNativeError(t, response)
	if failure.Code != code {
		t.Fatalf("error code = %q, want %q: %s", failure.Code, code, response.Body.String())
	}
	return failure
}

func TestConversationAPICommands(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	f := newConversationAPIFixture(t, &ConversationConfig{Enabled: true, ArchiveContents: objects})
	record := f.create(t, f.token, map[string]any{"title": "Commands"}).Conversation
	message := conversation.Command{Key: "hello", Kind: conversation.CommandMessage, Text: "Hello"}
	t.Run("validation", func(t *testing.T) {
		for _, command := range []conversation.Command{
			{Key: "", Kind: conversation.CommandMessage, Text: "x"},
			{Key: "k", Kind: "bogus"},
			{Key: "k", Kind: conversation.CommandMessage, Text: "   "},
			{Key: "k", Kind: conversation.CommandInterrupt},
		} {
			response := f.command(t, f.token, record.ID, command)
			requireNativeError(t, response, http.StatusUnprocessableEntity, "invalid_request")
		}
	})
	t.Run("sparse recovery advances empty examined pages", func(t *testing.T) {
		fixture := newCoordinatorFixture(t, "sparse_pending_scan")
		id := func(number int) string { return fmt.Sprintf("conv_%032x", number) }
		record := fixture.seed(t, "Pending cancellation", func(record *conversationRecord) {
			record.ID = id(2*conversationLifecycleBatchSize + 1)
		})
		fixture.history(t, &record, conversation.RoleAssistant, "Interrupted earlier turn", conversation.DeliveryInterrupted)
		target, ok := lastReply(fixture.messages(t, record.ID))
		if !ok {
			t.Fatal("pending cancellation target is missing")
		}
		now := fixture.service.config.Clock()
		if err := fixture.service.config.TenantRepository.WriteTenant(t.Context(), fixture.organization, corestore.Serving, func(w tenantstore.Writer) error {
			for number := 1; number <= 2*conversationLifecycleBatchSize; number++ {
				if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: fixture.organization, ProjectID: fixture.project.ID, ID: id(number), OwnerPrincipalID: fixture.owner, Origin: conversationOriginUser, Title: "Inactive conversation", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, Execution: conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now}, Preferences: conversation.DefaultPreferences(), CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			_, _, err := w.ReserveCommand(t.Context(), conversationstore.Command{OrganizationID: fixture.organization, ConversationID: record.ID, Key: "sparse_cancel", Kind: conversation.CommandCancel, TargetTurnID: target.ID, RequestHash: "sparse_cancel", Receipt: conversation.Receipt{Key: "sparse_cancel", Kind: conversation.CommandCancel, Status: conversation.DeliverySaved, UpdatedAt: now}, CreatedAt: now, UpdatedAt: now})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for page := 1; page <= 3; page++ {
			if err := fixture.conversations.WakePendingPG(t.Context(), fixture.organization); err != nil {
				t.Fatal(err)
			}
			wantBoundary, wantStatus := "", conversation.DeliveryDelivered
			if page < 3 {
				wantBoundary, wantStatus = id(page*conversationLifecycleBatchSize), conversation.DeliverySaved
			}
			if got := fixture.conversations.LifecycleCursor("pending"); got != wantBoundary {
				t.Fatalf("page %d examined boundary=%q want=%q", page, got, wantBoundary)
			}
			if err := fixture.service.config.TenantRepository.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
				command, found, err := r.Command(t.Context(), record.ID, "sparse_cancel")
				if err == nil && (!found || command.Receipt.Status != wantStatus || command.TargetTurnID != target.ID) {
					t.Fatalf("page %d cancellation=%+v want=%s target=%s", page, command, wantStatus, target.ID)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("message replay and conflict", func(t *testing.T) {
		first := f.command(t, f.token, record.ID, message)
		requireNativeStatus(t, first, http.StatusOK)
		var receipt conversation.Receipt
		decodeHubResponse(t, first, &receipt)
		if receipt.Status != conversation.DeliverySaved || receipt.Error != nil || receipt.MessageID == "" {
			t.Fatalf("receipt = %#v", receipt)
		}
		replay := f.command(t, f.token, record.ID, message)
		requireNativeStatus(t, replay, http.StatusOK)
		if replay.Body.String() != first.Body.String() {
			t.Fatalf("replay = %s, want %s", replay.Body.String(), first.Body.String())
		}
		conflict := f.command(t, f.token, record.ID, conversation.Command{Key: "hello", Kind: conversation.CommandMessage, Text: "Different"})
		requireNativeError(t, conflict, http.StatusConflict, "idempotency_conflict")
		snapshot := f.snapshot(t, f.token, record.ID)
		if len(snapshot.Messages) != 1 {
			t.Fatalf("messages = %d, want 1", len(snapshot.Messages))
		}
		other := f.create(t, f.token, map[string]any{"title": "Separate command scope"}).Conversation
		otherResponse := f.command(t, f.token, other.ID, message)
		requireNativeStatus(t, otherResponse, http.StatusOK)
		var otherReceipt conversation.Receipt
		decodeHubResponse(t, otherResponse, &otherReceipt)
		if otherReceipt.MessageID == "" || otherReceipt.MessageID == receipt.MessageID {
			t.Fatal("two conversations shared a command receipt")
		}
	})
	t.Run("unsupported and rejected controls", func(t *testing.T) {
		for _, test := range []struct {
			command conversation.Command
			status  int
			code    string
		}{
			{conversation.Command{Key: "cont", Kind: conversation.CommandContinue}, http.StatusUnprocessableEntity, "unsupported_control"},
			{conversation.Command{Key: "intr", Kind: conversation.CommandInterrupt, Expected: conversation.Expected{AttemptID: "att_x"}}, http.StatusConflict, "stale_execution"},
			{conversation.Command{Key: "ans", Kind: conversation.CommandAnswer, QuestionID: "q_missing", Answers: map[string][]string{"p": {"a"}}}, http.StatusNotFound, "not_found"},
			{conversation.Command{Key: "retry", Kind: conversation.CommandRetry, MessageID: conversation.NewMessageID()}, http.StatusUnprocessableEntity, "invalid_request"},
		} {
			before := objects.publications
			requireNativeError(t, f.command(t, f.token, record.ID, test.command), test.status, test.code)
			if objects.publications != before {
				t.Errorf("rejected %s published %d objects", test.command.Kind, objects.publications-before)
			}
		}
		response := f.command(t, f.token, record.ID, conversation.Command{Key: "cancel", Kind: conversation.CommandCancel})
		requireNativeStatus(t, response, http.StatusOK)
		var receipt conversation.Receipt
		decodeHubResponse(t, response, &receipt)
		if receipt.Status != conversation.DeliveryRejected || receipt.Error == nil || receipt.Error.Code != "no_active_turn" {
			t.Fatalf("cancel receipt = %#v", receipt)
		}
	})
	for _, stage := range []string{"intent", "completion"} {
		t.Run("cancel "+stage+" persistence and successor replay", func(t *testing.T) {
			fixture := newCoordinatorFixture(t, "api_cancel_"+stage)
			api := conversationAPIFixture{nativeFixture: fixture.nativeFixture, ownerID: fixture.owner}
			contexts := make(chan context.Context, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			fixture.backend.setRun(func(ctx context.Context, _ int, _ runner.AgentToolHandler, _ runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
				contexts <- ctx
				select {
				case <-ctx.Done():
					return runner.AgentTurnResult{}, ctx.Err()
				case <-release:
					return runner.AgentTurnResult{}, nil
				}
			})
			record := fixture.seed(t, "Cancellation persistence", nil)
			fixture.say(t, &record, "First turn")
			nextContext := func() context.Context {
				select {
				case ctx := <-contexts:
					return ctx
				case <-testenv.WaitContext(t, t.Context()).Done():
					t.Fatal("coordinator turn did not start")
					return nil
				}
			}
			first := nextContext()
			runtime := fixture.coordinator().(*coordinator.Coordinator)
			originalTurnDone, ok := runtime.TurnDone(record.ID)
			if !ok {
				t.Fatal("active coordinator turn is missing")
			}
			assistant, ok := lastReply(fixture.messages(t, record.ID))
			if !ok {
				t.Fatal("active coordinator assistant is missing")
			}
			original := fixture.service.config.TenantRepository
			repository := &conversationCancelFailureRepository{Repository: original}
			repository.intent.Store(stage == "intent")
			repository.completion.Store(stage == "completion")
			fixture.service.config.TenantRepository = repository
			t.Cleanup(func() { fixture.service.config.TenantRepository = original })
			stale := conversation.Command{Key: "cancel_wrong_turn", Kind: conversation.CommandCancel, Expected: conversation.Expected{TurnID: "turn_other"}}
			requireNativeError(t, api.command(t, api.token, record.ID, stale), http.StatusConflict, "stale_execution")
			select {
			case <-first.Done():
				t.Fatal("stale expected turn cancelled the active turn")
			default:
			}
			if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
				_, found, err := r.Command(t.Context(), record.ID, stale.Key)
				if found {
					t.Fatal("stale expected turn persisted a cancellation")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			command := conversation.Command{Key: "cancel_original", Kind: conversation.CommandCancel, Expected: conversation.Expected{TurnID: assistant.ID}}
			response := api.command(t, api.token, record.ID, command)
			if stage == "intent" {
				requireNativeStatus(t, response, http.StatusInternalServerError)
				if repository.intentFailures.Load() == 0 {
					t.Fatal("intent persistence failure was not injected")
				}
				select {
				case <-first.Done():
					t.Fatal("rolled-back cancel stopped the active turn without a receipt")
				default:
				}
				if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
					_, found, err := r.Command(t.Context(), record.ID, command.Key)
					if found {
						t.Fatal("rolled-back cancel retained a receipt")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				repository.intent.Store(false)
				response = api.command(t, api.token, record.ID, command)
			}
			requireNativeStatus(t, response, http.StatusOK)
			var accepted conversation.Receipt
			decodeHubResponse(t, response, &accepted)
			if accepted.Status != conversation.DeliverySaved && accepted.Status != conversation.DeliveryDelivered {
				t.Fatalf("cancel has no durable delivery state: %+v", accepted)
			}
			if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
				stored, found, err := r.Command(t.Context(), record.ID, command.Key)
				if err == nil && (!found || stored.TargetTurnID != assistant.ID || !stored.Receipt.Status.Valid()) {
					t.Fatalf("committed cancellation intent is invalid: %+v", stored)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}

			select {
			case <-first.Done():
			case <-testenv.WaitContext(t, t.Context()).Done():
				t.Fatal("committed cancel did not stop its intended turn")
			}
			fixture.waitAssistant(t, record.ID, conversation.DeliveryInterrupted)
			waitUntil(t, "cancelled coordinator turn settled", func() bool { return fixture.conversation(t, record.ID).Execution.Status == conversation.ExecutionIdle })
			if stage == "completion" {
				if repository.completionFailures.Load() == 0 {
					t.Fatal("completion persistence failure was not injected")
				}
				if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
					stored, found, err := r.Command(t.Context(), record.ID, command.Key)
					if err == nil && (!found || stored.Receipt.Status != conversation.DeliverySaved) {
						t.Fatalf("committed cancel intent was lost: found=%t receipt=%+v", found, stored.Receipt)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
				stored, found, err := r.Command(t.Context(), record.ID, command.Key)
				if err != nil {
					return err
				}
				if !found || stored.TargetTurnID != assistant.ID {
					t.Fatalf("cancel target was not retained: %+v", stored)
				}
				if stage == "completion" {
					commands, err := r.PendingCoordinatorCommands(t.Context(), record.ID, "", corestore.MaxPageSize)
					if err != nil {
						return err
					}
					if len(commands.Items) != 1 || commands.Items[0].Key != command.Key {
						t.Fatalf("pending coordinator command=%+v", commands)
					}
					pending, err := r.PendingConversations(t.Context(), "", corestore.MaxPageSize)
					if err != nil {
						return err
					}
					found := false
					for _, entry := range pending.Items {
						if entry.ID == record.ID && !entry.Linked {
							found = true
						}
					}
					if !found {
						t.Fatal("pending cancellation is absent from existing recovery wake scan")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-originalTurnDone:
			case <-testenv.WaitContext(t, t.Context()).Done():
				t.Fatal("original coordinator turn did not release its ownership")
			}

			fixture.say(t, &record, "Successor turn")
			var successor context.Context
			waitUntil(t, "successor coordinator turn started", func() bool {
				select {
				case successor = <-contexts:
					return true
				default:
				}
				if reply, ok := lastReply(fixture.messages(t, record.ID)); ok && reply.ID != assistant.ID && (reply.Delivery == conversation.DeliveryInterrupted || reply.Delivery == conversation.DeliveryFailed || reply.Delivery == conversation.DeliveryCompleted) {
					t.Fatalf("pending cancellation stopped successor before provider start: %+v", reply)
				}
				return false
			})
			repository.completion.Store(false)
			replay := api.command(t, api.token, record.ID, command)
			requireNativeStatus(t, replay, http.StatusOK)
			var receipt conversation.Receipt
			decodeHubResponse(t, replay, &receipt)
			if receipt.Status != conversation.DeliveryDelivered {
				t.Fatalf("cancel completion is not replayable: %+v", receipt)
			}
			select {
			case <-successor.Done():
				t.Fatal("replayed cancel stopped the successor turn")
			default:
			}
			repeated := api.command(t, api.token, record.ID, command)
			requireNativeStatus(t, repeated, http.StatusOK)
			if repeated.Body.String() != replay.Body.String() {
				t.Fatalf("completed replay changed: %s != %s", repeated.Body.String(), replay.Body.String())
			}
			select {
			case <-successor.Done():
				t.Fatal("completed cancel replay stopped the successor turn")
			default:
			}
		})
	}

	t.Run("cancel recovery scan context budget", func(t *testing.T) {
		objects := &conversationCancelBlockingContents{conversationContentFixture: &conversationContentFixture{}, entered: make(chan context.Context, 2), release: make(chan struct{})}
		fixture := newConfiguredCoordinatorFixture(t, "cancel_scan_budget", func(cfg *Config) { cfg.Conversation.ArchiveContents = objects })
		ids := []string{}
		for _, title := range []string{"First pending cancel", "Second pending cancel"} {
			record := fixture.seed(t, title, nil)
			fixture.history(t, &record, conversation.RoleAssistant, "Interrupted earlier turn", conversation.DeliveryInterrupted)
			target, ok := lastReply(fixture.messages(t, record.ID))
			if !ok {
				t.Fatal("scan fixture target assistant is missing")
			}

			ids = append(ids, record.ID)
			now := fixture.service.config.Clock()
			if err := fixture.service.config.TenantRepository.WriteTenant(t.Context(), fixture.organization, corestore.Serving, func(w tenantstore.Writer) error {
				_, _, err := w.ReserveCommand(t.Context(), conversationstore.Command{OrganizationID: fixture.organization, ConversationID: record.ID, Key: "scan_cancel", Kind: conversation.CommandCancel, TargetTurnID: target.ID, RequestHash: "scan_" + record.ID, Receipt: conversation.Receipt{Key: "scan_cancel", Kind: conversation.CommandCancel, Status: conversation.DeliverySaved, UpdatedAt: now}, CreatedAt: now, UpdatedAt: now})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		organization, err := fixture.conversations.LifecycleOrganization()
		if err != nil || organization != fixture.organization {
			t.Fatalf("lifecycle organization=%s expected=%s error=%v", organization, fixture.organization, err)
		}

		if !fixture.coordinator().Available() {
			t.Fatal("coordinator delivery is unavailable in scan fixture")
		}
		if fixture.conversations.Store.Contents != objects {
			t.Fatal("scan fixture storage is not installed")
		}
		if err := fixture.service.config.TenantRepository.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
			page, err := r.PendingConversations(t.Context(), "", corestore.MaxPageSize)
			if err == nil && len(page.Items) != len(ids) {
				t.Fatalf("scan fixture pending rows=%+v", page)
			}
			for _, entry := range page.Items {
				if entry.Linked {
					t.Fatalf("pending cancellation classified as linked: %+v", entry)
				}
			}
			for _, id := range ids {
				commands, readErr := r.PendingCoordinatorCommands(t.Context(), id, "", corestore.MaxPageSize)
				if readErr != nil {
					return readErr
				}
				if len(commands.Items) != 1 || commands.Items[0].Receipt.Status != conversation.DeliverySaved {
					t.Fatalf("pending commands for %s: %+v", id, commands)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}

		original := fixture.service.config.TenantRepository
		repository := &conversationCancelFailureRepository{Repository: original, scanContexts: make(chan context.Context, 1)}
		fixture.service.config.TenantRepository = repository
		objects.block.Store(true)
		callerDeadline := time.Now().Add(time.Minute)
		parent, cancel := context.WithDeadline(context.WithValue(t.Context(), conversationCancelScanContextKey{}, true), callerDeadline)
		done := make(chan struct{})
		var scanErr error
		go func() { scanErr = fixture.conversations.WakePendingPG(parent, fixture.organization); close(done) }()
		t.Cleanup(func() { cancel(); close(objects.release); <-done; fixture.service.config.TenantRepository = original })
		var storage, scan context.Context
		select {
		case storage = <-objects.entered:
		case <-done:
			t.Fatalf("scan exited before reaching storage: %v", scanErr)
		case <-testenv.WaitContext(t, t.Context()).Done():
			t.Fatal("pending cancellation did not reach storage")
		}
		select {
		case scan = <-repository.scanContexts:
		case <-testenv.WaitContext(t, t.Context()).Done():
			t.Fatal("lifecycle scan context was not captured")
		}
		cancel()
		select {
		case <-storage.Done():
		default:
			t.Fatal("blocked delivery detached from lifecycle cancellation")
		}
		scanDeadline, scanBound := scan.Deadline()
		storageDeadline, storageBound := storage.Deadline()
		if !scanBound || !storageBound || !storageDeadline.Equal(scanDeadline) || !scanDeadline.Equal(callerDeadline) {
			t.Fatalf("storage budget=%s scan budget=%s caller budget=%s", storageDeadline, scanDeadline, callerDeadline)
		}
		select {
		case <-done:
		case <-testenv.WaitContext(t, t.Context()).Done():
			t.Fatal("cancelled lifecycle scan did not terminate")
		}
		if !errors.Is(scanErr, context.Canceled) {
			t.Fatalf("scan cancellation error=%v", scanErr)
		}
		if objects.calls.Load() != 1 {
			t.Fatalf("cancelled scan visited %d storage operations, want 1", objects.calls.Load())
		}
		if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
			for _, id := range ids {
				command, found, err := r.Command(t.Context(), id, "scan_cancel")
				if err != nil {
					return err
				}
				if !found || command.Receipt.Status != conversation.DeliverySaved {
					t.Fatalf("cancelled scan consumed intent: id=%s command=%+v", id, command)
				}
			}
			pending, err := r.PendingConversations(t.Context(), "", corestore.MaxPageSize)
			if err != nil {
				return err
			}
			if len(pending.Items) != len(ids) {
				t.Fatalf("recoverable pending conversations=%+v", pending)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	for _, kind := range []string{"ordinary", "child deadline"} {
		t.Run("cancel recovery scan continues after "+kind, func(t *testing.T) {
			fixture := newCoordinatorFixture(t, "scan_continuation")
			issue := fixture.create(t, "Linked controls")
			ids := []string{}
			for index := 1; index <= 4; index++ {
				record := fixture.seed(t, "Pending scan work", func(record *conversationRecord) {
					record.ID = fmt.Sprintf("conv_%032x", index)
					if index == 3 {
						record.WorkItemID = string(issue.WorkItemID)
						linkedAt := fixture.service.config.Clock()
						record.LinkedAt = &linkedAt
						record.Visibility = conversation.VisibilityShared
					}
				})
				ids = append(ids, record.ID)
				if index == 3 {
					fixture.history(t, &record, conversation.RoleUser, "Queued linked work", conversation.DeliverySaved)
					continue
				}
				fixture.history(t, &record, conversation.RoleAssistant, "Interrupted earlier turn", conversation.DeliveryInterrupted)
				target, ok := lastReply(fixture.messages(t, record.ID))
				if !ok {
					t.Fatal("pending cancellation target is missing")
				}
				now := fixture.service.config.Clock()
				if err := fixture.service.config.TenantRepository.WriteTenant(t.Context(), fixture.organization, corestore.Serving, func(w tenantstore.Writer) error {
					_, _, err := w.ReserveCommand(t.Context(), conversationstore.Command{OrganizationID: fixture.organization, ConversationID: record.ID, Key: "scan_continue", Kind: conversation.CommandCancel, TargetTurnID: target.ID, RequestHash: "scan_" + record.ID, Receipt: conversation.Receipt{Key: "scan_continue", Kind: conversation.CommandCancel, Status: conversation.DeliverySaved, UpdatedAt: now}, CreatedAt: now, UpdatedAt: now})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			original := fixture.service.config.TenantRepository
			var firstPage conversationstore.PendingConversationPage
			if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				firstPage, err = r.PendingConversations(t.Context(), "", 3)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(firstPage.Items) != 3 || firstPage.Items[0].ID != ids[0] || firstPage.Items[2].ID != ids[2] || !firstPage.Items[2].Linked || firstPage.Next != ids[2] {
				t.Fatalf("scan prerequisites=%+v", firstPage)
			}
			failure := errors.New("injected per-conversation delivery failure")
			if kind == "child deadline" {
				failure = fmt.Errorf("storage child deadline: %w", context.DeadlineExceeded)
			}
			repository := &conversationCancelFailureRepository{Repository: original, pendingLimit: 3, completionConversation: ids[0], completionError: failure}
			repository.completion.Store(true)
			fixture.service.config.TenantRepository = repository
			controls := &conversationScanControlSignals{conversationControlRouter: fixture.conversations.Controls, wakes: make(chan string, 4)}
			fixture.conversations.Controls = controls
			t.Cleanup(func() { fixture.service.config.TenantRepository = original })
			ctx := context.WithValue(t.Context(), conversationCancelScanContextKey{}, true)
			err := fixture.conversations.WakePendingPG(ctx, fixture.organization)
			if !errors.Is(err, failure) || ctx.Err() != nil {
				t.Fatalf("independent delivery error=%v scan context=%v", err, ctx.Err())
			}
			requireReceipt := func(id string, status conversation.Delivery) {
				if err := original.ReadTenant(t.Context(), fixture.organization, corestore.Serving, func(r tenantstore.Reader) error {
					command, found, err := r.Command(t.Context(), id, "scan_continue")
					if err == nil && (!found || command.Receipt.Status != status) {
						t.Fatalf("conversation %s receipt=%+v want=%s", id, command, status)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			requireReceipt(ids[0], conversation.DeliverySaved)
			requireReceipt(ids[1], conversation.DeliveryDelivered)
			select {
			case id := <-controls.wakes:
				if id != ids[2] {
					t.Fatalf("linked control wake=%s", id)
				}
			default:
				t.Fatal("earlier failure starved later linked control work")
			}
			if got := fixture.conversations.LifecycleCursor("pending"); got != firstPage.Next {
				t.Fatalf("traversed-page cursor=%q want=%q", got, firstPage.Next)
			}
			if err := fixture.conversations.WakePendingPG(ctx, fixture.organization); err != nil {
				t.Fatalf("later page did not progress: %v", err)
			}
			requireReceipt(ids[3], conversation.DeliveryDelivered)
			if got := fixture.conversations.LifecycleCursor("pending"); got != "" {
				t.Fatalf("cursor did not wrap: %q", got)
			}
			if err := fixture.conversations.WakePendingPG(ctx, fixture.organization); !errors.Is(err, failure) {
				t.Fatalf("wrapped failed intent=%v", err)
			}
			requireReceipt(ids[0], conversation.DeliverySaved)
			if repository.completionFailures.Load() != 2 {
				t.Fatalf("failed intent attempts=%d want=2 across wrap", repository.completionFailures.Load())
			}
		})
	}

	t.Run("other principal cannot see private", func(t *testing.T) {
		response := f.command(t, f.other, record.ID, message)
		requireNativeError(t, response, http.StatusNotFound, "not_found")
	})
	// A settled conversation is not read-only: the command is accepted and
	// the conversation goes back to active.
	t.Run("a settled conversation accepts commands and unsettles", func(t *testing.T) {
		settled := f.create(t, f.token, map[string]any{"title": "Old"}).Conversation
		f.settle(t, settled.ID)
		if got := f.snapshot(t, f.token, settled.ID).Conversation.Status; got != conversation.StatusSettled {
			t.Fatalf("status = %q, want settled", got)
		}
		requireNativeStatus(t, f.command(t, f.token, settled.ID, message), http.StatusOK)
		if got := f.snapshot(t, f.token, settled.ID).Conversation.Status; got != conversation.StatusActive {
			t.Fatalf("status after a command = %q, want active", got)
		}
	})
}

func TestConversationPostgresAPIUsesTenantRecords(t *testing.T) {
	t.Parallel()
	f := newConversationAPIFixture(t, nil)
	repository := f.service.config.TenantRepository

	contents := f.service.conversations.Store.Contents.(*conversationContentFixture)
	contents.setFail(true)
	failed := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations", f.token, map[string]any{"key": "pg-failed-create", "title": "Example"})
	if failed.Code < http.StatusInternalServerError {
		t.Fatalf("object publication failure status = %d, want server error", failed.Code)
	}
	contents.setFail(false)

	body := map[string]any{"key": "pg-create", "title": "Example", "first_message": map[string]any{"key": "pg-first", "text": "hello from PostgreSQL"}}
	apiCredentialValue, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.commandCreateConversation(t.Context(), hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: apiCredentialValue}, conversationCreateRequest{Key: "pg-create", Title: "Example", FirstMessage: &conversationFirstMessage{Key: "pg-first", Text: "hello from PostgreSQL"}}); err != nil {
		t.Fatalf("commandCreateConversation() error = %v", err)
	}
	created := f.create(t, f.token, body)
	if created.Receipt == nil || created.Receipt.Key != "pg-first" {
		t.Fatalf("create receipt = %+v", created.Receipt)
	}
	replay := f.create(t, f.token, body)
	if replay.Conversation.ID != created.Conversation.ID {
		t.Fatalf("create replay id = %q, want %q", replay.Conversation.ID, created.Conversation.ID)
	}
	second := f.command(t, f.token, created.Conversation.ID, conversation.Command{Key: "pg-second", Kind: conversation.CommandMessage, Text: "another message"})
	requireNativeStatus(t, second, http.StatusOK)
	commandReplay := f.command(t, f.token, created.Conversation.ID, conversation.Command{Key: "pg-second", Kind: conversation.CommandMessage, Text: "another message"})
	requireNativeStatus(t, commandReplay, http.StatusOK)
	conflict := f.command(t, f.token, created.Conversation.ID, conversation.Command{Key: "pg-second", Kind: conversation.CommandMessage, Text: "different message"})
	requireNativeError(t, conflict, http.StatusConflict, "idempotency_conflict")
	snapshot := f.snapshot(t, f.token, created.Conversation.ID)
	if len(snapshot.Messages) != 2 || snapshot.Messages[0].Text != "hello from PostgreSQL" || snapshot.Messages[1].Text != "another message" {
		t.Fatalf("PostgreSQL messages = %+v", snapshot.Messages)
	}
	patched := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/conversations/"+created.Conversation.ID, f.token, map[string]any{"title": "Renamed in PostgreSQL"})
	requireNativeStatus(t, patched, http.StatusOK)
	var record conversationstore.Conversation
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		record, err = r.Conversation(t.Context(), f.project.ID, created.Conversation.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if record.Title != "Renamed in PostgreSQL" || record.Revision < 2 {
		t.Fatalf("patched conversation = %+v", record)
	}
	preferences := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/conversations/"+created.Conversation.ID, f.token, map[string]any{"preferences": map[string]any{"reasoning_effort": "low"}})
	requireNativeStatus(t, preferences, http.StatusOK)
	if updated := f.snapshot(t, f.token, created.Conversation.ID); updated.Conversation.Preferences.ReasoningEffort != conversation.EffortLow || updated.Conversation.Title != "Renamed in PostgreSQL" {
		t.Fatalf("persisted preference patch=%+v", updated.Conversation)
	}
	unsupported := f.command(t, f.token, created.Conversation.ID, conversation.Command{Key: "pg-unlinked-continue", Kind: conversation.CommandContinue})
	requireNativeError(t, unsupported, http.StatusUnprocessableEntity, "unsupported_control")
	linked := f.link(t, f.token, created.Conversation.ID, "pg-link", true, "Example linked issue")
	requireNativeStatus(t, linked, http.StatusOK)
	var linkResult conversationLinkResponse
	decodeHubResponse(t, linked, &linkResult)
	if linkResult.Conversation.Visibility != conversation.VisibilityShared || linkResult.Issue.ID == "" {
		t.Fatalf("PostgreSQL link result = %+v, want shared conversation and linked issue", linkResult)
	}
	replayedLink := f.link(t, f.token, created.Conversation.ID, "pg-link", true, "Example linked issue")
	requireNativeStatus(t, replayedLink, http.StatusOK)
	var replayedLinkResult conversationLinkResponse
	decodeHubResponse(t, replayedLink, &replayedLinkResult)
	if replayedLinkResult.Issue.ID != linkResult.Issue.ID || replayedLinkResult.Conversation.ID != linkResult.Conversation.ID {
		t.Fatalf("PostgreSQL link replay = %+v, want issue %q and conversation %q", replayedLinkResult, linkResult.Issue.ID, linkResult.Conversation.ID)
	}
	var linkedRecord conversationstore.Conversation
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		linkedRecord, err = r.Conversation(t.Context(), f.project.ID, created.Conversation.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if linkedRecord.WorkItemID != linkResult.Issue.ID || linkedRecord.Visibility != conversation.VisibilityShared {
		t.Fatalf("stored PostgreSQL conversation link = %+v, want work item %q and shared visibility", linkedRecord, linkResult.Issue.ID)
	}
	if err := repository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		current, err := w.LockConversation(t.Context(), f.project.ID, created.Conversation.ID)
		if err != nil {
			return err
		}
		current.Execution = conversation.Execution{Status: conversation.ExecutionCompleted, Owner: conversation.Owner{AttemptID: "attempt-finished", RunID: "run-example", LeaseID: "lease-example", FencingToken: 7}}
		if _, err := w.UpdateConversation(t.Context(), current, current.Revision); err != nil {
			return err
		}
		return w.RecordStart(t.Context(), "attempt-finished", created.Conversation.ID, f.service.config.Clock())
	}); err != nil {
		t.Fatal(err)
	}
	var beforeContinue conversationstore.Conversation
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		beforeContinue, err = r.Conversation(t.Context(), f.project.ID, created.Conversation.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	continueCommand := conversation.Command{Key: "pg-continue", Kind: conversation.CommandContinue, Text: "Continue the example issue", Expected: conversation.Expected{AttemptID: "attempt-finished"}}
	missingExpected := f.command(t, f.token, created.Conversation.ID, conversation.Command{Key: "pg-continue-missing-attempt", Kind: conversation.CommandContinue, Text: "Continue the example issue"})
	requireNativeError(t, missingExpected, http.StatusUnprocessableEntity, "invalid_request")
	f.service.config.ConversationDispatch = nil
	refused := f.command(t, f.token, created.Conversation.ID, continueCommand)
	requireNativeError(t, refused, http.StatusServiceUnavailable, "unavailable")
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		if _, found, err := r.Command(t.Context(), created.Conversation.ID, continueCommand.Key); err != nil || found {
			return errors.Join(err, errors.New("continue command reservation survived missing dispatch participant"))
		}
		messages, err := r.Messages(t.Context(), created.Conversation.ID, 0, 20)
		if err != nil {
			return err
		}
		if int64(len(messages.Items)) != beforeContinue.MessageCount {
			return errors.New("continue message survived missing dispatch participant")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var dispatches int
	var dispatchFences []leasestore.Fence
	f.service.config.ConversationDispatch = conversationDispatchRequestFunc(func(_ context.Context, _ tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, _ time.Time) error {
		dispatches++
		dispatchFences = append(dispatchFences, fence)
		if project != f.project.ID || item != linkResult.Issue.ID {
			t.Fatalf("dispatch target = %s/%s, want %s/%s", project, item, f.project.ID, linkResult.Issue.ID)
		}
		return nil
	})
	continued := f.command(t, f.token, created.Conversation.ID, continueCommand)
	requireNativeStatus(t, continued, http.StatusOK)
	replayedContinue := f.command(t, f.token, created.Conversation.ID, continueCommand)
	requireNativeStatus(t, replayedContinue, http.StatusOK)
	if dispatches != 1 {
		t.Fatalf("dispatch participant calls = %d, want one across replay", dispatches)
	}
	if dispatchFences[0] != (leasestore.Fence{LeaseID: "lease-example", FencingToken: 7}) {
		t.Fatalf("continue dispatch fence = %+v, want lease-example/7", dispatchFences[0])
	}
	var retryable conversationstore.Message
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		commandRecord, found, err := r.Command(t.Context(), created.Conversation.ID, "pg-second")
		if err != nil || !found {
			return errors.Join(err, errors.New("retry fixture command is missing"))
		}
		retryable, err = r.Message(t.Context(), created.Conversation.ID, commandRecord.Receipt.MessageID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		message, err := w.Message(t.Context(), created.Conversation.ID, retryable.ID)
		if err != nil {
			return err
		}
		message.Delivery, message.UpdatedAt = conversation.DeliveryFailed, f.service.config.Clock()
		message, err = w.UpdateMessage(t.Context(), message, message.Revision)
		if err != nil {
			return err
		}
		if err := appendPGConversationEvent(t.Context(), w, f.project.OrganizationID, created.Conversation.ID, conversation.EventMessageUpdated, projectMessage(conversationMessageFromStore(message)), message.UpdatedAt); err != nil {
			return err
		}
		commandRecord, found, err := w.Command(t.Context(), created.Conversation.ID, retryable.CommandKey)
		if err != nil || !found {
			return errors.Join(err, errors.New("retry fixture command receipt is missing"))
		}
		commandRecord.Receipt.Status, commandRecord.UpdatedAt = conversation.DeliveryFailed, message.UpdatedAt
		return w.UpdateCommand(t.Context(), commandRecord)
	}); err != nil {
		t.Fatal(err)
	}
	retryCommand := conversation.Command{Key: "pg-retry", Kind: conversation.CommandRetry, MessageID: retryable.ID}
	retried := f.command(t, f.token, created.Conversation.ID, retryCommand)
	requireNativeStatus(t, retried, http.StatusOK)
	replayedRetry := f.command(t, f.token, created.Conversation.ID, retryCommand)
	requireNativeStatus(t, replayedRetry, http.StatusOK)
	if dispatches != 2 {
		t.Fatalf("dispatch participant calls after retry replay = %d, want two total", dispatches)
	}
	if dispatchFences[1] != (leasestore.Fence{}) {
		t.Fatalf("retry dispatch fence = %+v, want no current owner fence", dispatchFences[1])
	}
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		message, err := r.Message(t.Context(), created.Conversation.ID, retryable.ID)
		if err != nil {
			return err
		}
		if message.Delivery != conversation.DeliveryQueued {
			return fmt.Errorf("retried delivery = %q, want queued", message.Delivery)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if created.Conversation.ID == "" {
		t.Fatal("created conversation has no id")
	}
}

type conversationCancelFailureRepository struct {
	tenantstore.Repository
	intent                 atomic.Bool
	completion             atomic.Bool
	intentFailures         atomic.Int32
	completionFailures     atomic.Int32
	scanContexts           chan context.Context
	pendingLimit           int
	completionConversation string
	completionError        error
}

func (r *conversationCancelFailureRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	if r.scanContexts != nil && workload == corestore.Background && ctx.Value(conversationCancelScanContextKey{}) == true {
		select {
		case r.scanContexts <- ctx:
		default:
		}
	}
	if r.pendingLimit > 0 && workload == corestore.Background && ctx.Value(conversationCancelScanContextKey{}) == true {
		return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
			return read(conversationCancelScanReader{Reader: reader, limit: r.pendingLimit})
		})
	}
	return r.Repository.ReadTenant(ctx, organization, workload, read)
}

func (r *conversationCancelFailureRepository) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	return r.Repository.WriteTenant(ctx, organization, workload, func(w tenantstore.Writer) error { return write(conversationCancelFailureWriter{Writer: w, owner: r}) })
}

type conversationCancelFailureWriter struct {
	tenantstore.Writer
	owner *conversationCancelFailureRepository
}

func (w conversationCancelFailureWriter) UpdateCommand(ctx context.Context, command conversationstore.Command) error {
	if command.Kind == conversation.CommandCancel && command.Receipt.Status == conversation.DeliveryDelivered && w.owner.completion.Load() && (w.owner.completionConversation == "" || command.ConversationID == w.owner.completionConversation) {
		w.owner.completionFailures.Add(1)
		if w.owner.completionError != nil {
			return w.owner.completionError
		}
		return errors.New("injected cancellation completion persistence failure")
	}
	return w.Writer.UpdateCommand(ctx, command)
}

func (w conversationCancelFailureWriter) AppendConversationEvent(ctx context.Context, event conversationstore.Event) (conversationstore.Event, error) {
	if event.Type == conversation.EventCommandReceipt && w.owner.intent.Load() {
		var receipt conversation.Receipt
		if json.Unmarshal(event.Data, &receipt) == nil && receipt.Kind == conversation.CommandCancel {
			w.owner.intentFailures.Add(1)
			return conversationstore.Event{}, errors.New("injected cancellation intent persistence failure")
		}
	}
	return w.Writer.AppendConversationEvent(ctx, event)
}

type conversationCancelScanContextKey struct{}

type conversationCancelBlockingContents struct {
	*conversationContentFixture
	block   atomic.Bool
	calls   atomic.Int32
	entered chan context.Context
	release chan struct{}
}

func (s *conversationCancelBlockingContents) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	if !s.block.Load() {
		return s.conversationContentFixture.PublishContent(ctx, organization, content)
	}
	s.calls.Add(1)
	select {
	case s.entered <- ctx:
	default:
	}
	select {
	case <-ctx.Done():
		return attachment.ArchiveReference{}, ctx.Err()
	case <-s.release:
		return attachment.ArchiveReference{}, errors.New("released blocked cancellation storage")
	}
}

func (s *conversationCancelBlockingContents) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if !s.block.Load() {
		return s.conversationContentFixture.PublishContentReference(ctx, organization, ref, content)
	}
	s.calls.Add(1)
	select {
	case s.entered <- ctx:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return errors.New("released blocked cancellation storage")
	}
}

type conversationCancelScanReader struct {
	tenantstore.Reader
	limit int
}

func (r conversationCancelScanReader) PendingConversations(ctx context.Context, after string, limit int) (conversationstore.PendingConversationPage, error) {
	return r.Reader.PendingConversations(ctx, after, min(limit, r.limit))
}

type conversationScanControlSignals struct {
	conversationControlRouter
	wakes chan string
}

func (s *conversationScanControlSignals) Wake(id string) {
	s.wakes <- id
	s.conversationControlRouter.Wake(id)
}
