package conversation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type deletableRunDetails struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (d *deletableRunDetails) StoreDetail(_ context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.data == nil {
		d.data = map[string][]byte{}
	}
	d.data[ref.Key] = bytes.Clone(content)
	return ref, nil
}

func (d *deletableRunDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if err := ref.Validate(organization); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	raw, ok := d.data[ref.Key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(raw), nil
}

type subjectRefreshBackend struct {
	mu       sync.Mutex
	requests []runner.AgentTurnRequest
	results  []runner.AgentToolResult
	run      func(context.Context, int, runner.AgentToolHandler, runner.AgentUpdateHandler) (runner.AgentTurnResult, error)
}

func (b *subjectRefreshBackend) setRun(fn func(context.Context, int, runner.AgentToolHandler, runner.AgentUpdateHandler) (runner.AgentTurnResult, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.run = fn
}

func (b *subjectRefreshBackend) turns() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.requests)
}

func (b *subjectRefreshBackend) request(t *testing.T, index int) runner.AgentTurnRequest {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if index < 0 || index >= len(b.requests) {
		t.Fatalf("missing backend request %d (have %d)", index, len(b.requests))
	}
	return b.requests[index]
}

func (b *subjectRefreshBackend) toolResults() []runner.AgentToolResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]runner.AgentToolResult(nil), b.results...)
}

func (b *subjectRefreshBackend) RunTurn(ctx context.Context, request runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return b.RunTurnWithTools(ctx, request, nil, nil, onUpdate)
}

func (b *subjectRefreshBackend) RunTurnWithTools(ctx context.Context, request runner.AgentTurnRequest, _ []runner.AgentTool, handle runner.AgentToolHandler, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	b.mu.Lock()
	b.requests = append(b.requests, request)
	turn := len(b.requests)
	fn := b.run
	b.mu.Unlock()
	wrappedHandle := func(ctx context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
		result, err := handle(ctx, call)
		b.mu.Lock()
		b.results = append(b.results, result)
		b.mu.Unlock()
		return result, err
	}
	if fn != nil {
		return fn(ctx, turn, wrappedHandle, onUpdate)
	}
	return runner.AgentTurnResult{}, nil
}

func TestCoordinatorSubjectRefresh(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		sizes       []int
		unavailable bool
		escaped     bool
		api         bool
	}{
		{name: "ordinary history"},
		{name: "API origin", api: true},
		{name: "oversized page", sizes: []int{40000, 40000, 40000, 40000, 40000, 40000, 40000, 40000, 40000}},
		{name: "escaped oversized page", escaped: true, sizes: []int{8000, 8000, 8000, 8000, 8000, 8000, 8000, 8000, 8000}},
		{name: "single oversized record", sizes: []int{operatortool.MaxResultBytes + 1, 10}},
		{name: "failed history read", unavailable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			details := &deletableRunDetails{}
			backend := &subjectRefreshBackend{}
			h := hubfixture.Open(t, hubfixture.Config{
				RunDetails: details,
				Conversation: &conversations.ConversationConfig{
					Enabled:         true,
					Backend:         backend,
					Workspace:       t.TempDir(),
					ArchiveContents: &conversationContentFixture{},
				},
			})
			p := hubfixture.NewNative(t, h, h.Primary, "subject-refresh-"+strings.ReplaceAll(test.name, " ", "-"))
			ownerCred, err := p.Credential(t, p.Token)
			if err != nil {
				t.Fatal(err)
			}
			owner := ownerCred.ID
			issue := p.Create(t, "question subject")
			expected := map[string]tracker.HistoryDataOmission{}
			seedHistory := func(id, data string) {
				var payload tracker.CollaborationData
				unreadable := json.Unmarshal([]byte(data), &payload) != nil
				event := tracker.CollaborationEvent{ID: id, OrganizationID: h.Primary, ProjectID: p.Project.ID, AggregateID: issue.WorkItemID, Type: "workflow.transitioned", SchemaVersion: 1, Actor: tracker.Actor{Kind: "human", PrincipalID: owner}, RecordedAt: time.Now().UTC(), Data: payload}
				raw, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(id, "oversized-") {
					digest := sha256.Sum256(raw)
					expected[id] = tracker.HistoryDataOmission{Bytes: len(raw), SHA256: hex.EncodeToString(digest[:])}
				}
				stored, err := eventstore.NewContent(details).PrepareEvent(t.Context(), h.Primary, raw)
				if err != nil {
					t.Fatal(err)
				}
				if unreadable {
					details.mu.Lock()
					_, present := details.data[stored.PayloadObjectKey]
					delete(details.data, stored.PayloadObjectKey)
					details.mu.Unlock()
					if !present {
						t.Fatal("history object was not stored before deletion")
					}
					ref := eventstore.Reference(stored.PayloadObjectKey, stored.PayloadSHA256, stored.PayloadBytes, stored.PayloadContentBytes)
					if _, err := details.ReadDetail(t.Context(), string(h.Primary), ref); !errors.Is(err, artifact.ErrMissing) {
						t.Fatalf("deleted history object read = %v, want missing", err)
					}
				}
				if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					_, err := w.AppendEvent(t.Context(), stored)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			for index, size := range test.sizes {
				payload := strings.Repeat("x", size)
				if test.escaped {
					payload = strings.Repeat("\x00", size)
				}
				data, err := json.Marshal(tracker.CollaborationData{ReasonDetail: payload})
				if err != nil {
					t.Fatal(err)
				}
				id := fmt.Sprintf("oversized-%d", index)
				seedHistory(id, string(data))
			}
			if test.unavailable {
				seedHistory("unreadable-history", "[]")
			}
			for index := range 7 {
				body := fmt.Sprintf("earlier comment %d", index)
				hubfixture.RequireStatus(t, p.Request(t, http.MethodPost, p.Base+"/work-items/"+string(issue.WorkItemID)+"/comments", tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: body}, Body: body}), http.StatusOK)
			}

			createdResp := p.Request(t, http.MethodPost, p.Base+"/conversations", conversations.ConversationCreateRequest{
				Key:               hubapi.NewID("create"),
				Title:             "private questions",
				SubjectWorkItemID: string(issue.WorkItemID),
			})
			hubfixture.RequireStatus(t, createdResp, http.StatusCreated)
			var created conversations.ConversationCreatedResponse
			hubfixture.Decode(t, createdResp, &created)
			conversationID := created.Conversation.ID

			now := h.Now().UTC().Truncate(time.Microsecond)
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				row, err := w.Conversation(t.Context(), p.Project.ID, conversationID)
				if err != nil {
					return err
				}
				row.Execution.Status = conversation.ExecutionFailed
				row.Execution.Error = "read work_history: operator tool result exceeds 262144 bytes"
				if _, err := w.UpdateConversation(t.Context(), row, row.Revision); err != nil {
					return err
				}
				for _, msg := range []struct {
					role     conversation.Role
					text     string
					actor    conversation.Actor
					delivery conversation.Delivery
				}{
					{conversation.RoleUser, "why in Human Review?", conversation.Actor{Kind: conversation.ActorHuman, PrincipalID: owner}, conversation.DeliveryFailed},
					{conversation.RoleAssistant, "", conversation.Actor{Kind: conversation.ActorCoordinator}, conversation.DeliveryFailed},
				} {
					if _, err := w.CreateMessage(t.Context(), conversationstore.Message{
						OrganizationID: h.Primary,
						ConversationID: conversationID,
						ID:             conversation.NewMessageID(),
						Role:           msg.role,
						Kind:           conversation.MessageText,
						Text:           msg.text,
						Delivery:       msg.delivery,
						Actor:          msg.actor,
						CreatedAt:      now,
						UpdatedAt:      now,
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			readSnapshot := func() conversations.ConversationSnapshot {
				t.Helper()
				resp := p.Request(t, http.MethodGet, p.Base+"/conversations/"+conversationID, nil)
				hubfixture.RequireStatus(t, resp, http.StatusOK)
				var snap conversations.ConversationSnapshot
				hubfixture.Decode(t, resp, &snap)
				return snap
			}

			for index, body := range []string{"first context", "new context on follow up"} {
				hubfixture.RequireStatus(t, p.Request(t, http.MethodPost, p.Base+"/work-items/"+string(issue.WorkItemID)+"/comments", tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: body}, Body: body}), http.StatusOK)
				backend.setRun(func(ctx context.Context, turn int, handle runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
					request := backend.request(t, turn-1)
					if test.unavailable {
						if !strings.Contains(request.Prompt, `"work_history":{"cursor":"","error":`) {
							return runner.AgentTurnResult{}, errors.New("history read limitation missing")
						}
						return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "History is unavailable; I can answer from the issue and comments."})
					}
					cursor := ""
					seen := map[string]bool{}
					for {
						args, err := json.Marshal(map[string]any{"section": "work_history", "limit": 200, "cursor": cursor})
						if err != nil {
							return runner.AgentTurnResult{}, err
						}
						result, err := handle(ctx, runner.AgentToolCall{Name: "read_issue_history", Arguments: args})
						if err != nil {
							return runner.AgentTurnResult{}, err
						}
						if !result.Success || len(result.Content) > operatortool.MaxResultBytes {
							return runner.AgentTurnResult{}, errors.New("history result exceeded budget or failed")
						}
						var page operatortool.WorkReadResult[tracker.Page[tracker.CollaborationEvent]]
						if err := json.Unmarshal([]byte(result.Content), &page); err != nil {
							return runner.AgentTurnResult{}, err
						}
						for _, event := range page.Data.Items {
							if seen[event.ID] {
								return runner.AgentTurnResult{}, errors.New("history duplicated an event")
							}
							seen[event.ID] = true
							if len(test.sizes) > 0 && strings.HasPrefix(event.ID, "oversized-") {
								if test.sizes[0] > operatortool.MaxResultBytes && event.ID == "oversized-0" {
									if event.DataOmission == nil || *event.DataOmission != expected[event.ID] || event.Data.ReasonDetail != "" {
										return runner.AgentTurnResult{}, errors.New("oversized record lacks omission provenance")
									}
								} else if event.DataOmission != nil {
									return runner.AgentTurnResult{}, errors.New("bounded event unnecessarily omitted")
								}
							}
						}
						if page.Data.NextCursor == "" {
							break
						}
						if page.Data.NextCursor == cursor {
							return runner.AgentTurnResult{}, errors.New("history cursor did not advance")
						}
						cursor = page.Data.NextCursor
					}
					for index := range test.sizes {
						if !seen[fmt.Sprintf("oversized-%d", index)] {
							return runner.AgentTurnResult{}, errors.New("history skipped event")
						}
					}
					return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "I read the bounded history; omitted payloads remain an evidence limitation."})
				})

				response := p.Request(t, http.MethodPost, p.Base+"/conversations/"+conversationID+"/commands", conversation.Command{
					Key:  fmt.Sprintf("subject-question-%d", index),
					Kind: conversation.CommandMessage,
					Text: "Summarize this issue",
				})
				if response.Code != http.StatusOK {
					t.Fatalf("API turn=%d status=%d response=%s", index, response.Code, response.Body.String())
				}

				testenv.WaitUntil(t, t.Context(), func() error {
					if backend.turns() < index+1 {
						return errors.New("waiting for backend turn")
					}
					snap := readSnapshot()
					if snap.Conversation.Execution.Status != conversation.ExecutionIdle {
						return errors.New("waiting for execution idle")
					}
					for i := len(snap.Messages) - 1; i >= 0; i-- {
						if snap.Messages[i].Role == conversation.RoleAssistant {
							if snap.Messages[i].Delivery == conversation.DeliveryCompleted {
								return nil
							}
							return errors.New("waiting for assistant delivery")
						}
					}
					return errors.New("waiting for assistant message")
				})

				snap := readSnapshot()
				var assistant conversations.ConversationMessageResource
				found := false
				for i := len(snap.Messages) - 1; i >= 0; i-- {
					if snap.Messages[i].Role == conversation.RoleAssistant {
						assistant = snap.Messages[i]
						found = true
						break
					}
				}
				if !found || assistant.Delivery != conversation.DeliveryCompleted || assistant.Text == "" {
					t.Fatalf("empty or failed reply: %+v", assistant)
				}
				request := backend.request(t, index)
				if !strings.Contains(request.Prompt, body) || !strings.Contains(request.Prompt, "earlier comment 0") || !strings.Contains(request.Prompt, string(issue.WorkItemID)) {
					t.Fatalf("stale subject prompt: %s", request.Prompt)
				}
			}
			for _, result := range backend.toolResults() {
				if !result.Success {
					t.Fatalf("subject read failed: %s", result.Content)
				}
			}
			var before int
			if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
				comments, err := r.Comments(t.Context(), p.Project.ID, issue.WorkItemID, 0, 100)
				before = len(comments)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if before != 9 {
				t.Fatalf("coordinator wrote %d issue comments", before)
			}
		})
	}
}
