package coordinator_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/chat"
	convpkg "github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
)

func TestConversationActionDurableStateAcrossClients(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{
		Conversation: &hubserver.ConversationConfig{
			Enabled:         true,
			Workspace:       t.TempDir(),
			ArchiveContents: &contents{objects: map[string][]byte{}},
		},
	})
	created := f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", hubfixture.AdminToken, map[string]any{"key": "durable-action-chat"})
	hubfixture.RequireStatus(t, created, http.StatusCreated)
	var conv conversations.ConversationCreatedResponse
	hubfixture.Decode(t, created, &conv)
	conversationPath := f.Base + "/conversations/" + conv.Conversation.ID
	actionsPath := conversationPath + "/actions"

	firstChange := coordinator.SpriteChange{Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(true)}}
	firstRaw, err := json.Marshal(firstChange)
	if err != nil {
		t.Fatal(err)
	}
	cancelledAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_cancelled",
		Title:     "set sprite pool",
		Arguments: firstRaw,
	}

	// Client 1 cancels the first proposal through the authenticated conversation action owner.
	cancelPayload := cancelledAction
	cancelPayload.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelPayload), http.StatusOK)

	// Re-cancelling is idempotent.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelPayload), http.StatusOK)

	// Client 2 reloads the conversation snapshot with no browser-local state and observes the durable cancellation.
	snapshotResp := f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	var snapshot conversations.ConversationSnapshot
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundCancelled := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == cancelledAction.RequestID {
			foundCancelled++
			if data["operator_action_status"] != string(chat.ActionRejected) || message.Delivery != convpkg.DeliveryRejected {
				t.Fatalf("unexpected durable cancellation message: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundCancelled != 1 {
		t.Fatalf("found %d durable cancellation messages, want 1", foundCancelled)
	}

	// Client 2 cannot submit the cancelled proposal again.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelledAction), http.StatusConflict)

	// A separately authorized proposal in the same conversation can still execute.
	secondAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_allowed",
		Title:     "set sprite pool",
		Arguments: firstRaw,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, secondAction), http.StatusOK)

	// Client 2 reloads and sees the durable completion for the second proposal.
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundCompleted := false
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == secondAction.RequestID {
			foundCompleted = true
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected durable completion message: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if !foundCompleted {
		t.Fatal("durable completion message was not returned in conversation snapshot")
	}

	// Client 2 cannot cancel an already-completed proposal.
	cancelCompleted := secondAction
	cancelCompleted.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelCompleted), http.StatusConflict)

	// A second conversation in the same project has independent action state.
	otherCreated := f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", hubfixture.AdminToken, map[string]any{"key": "other-action-chat"})
	hubfixture.RequireStatus(t, otherCreated, http.StatusCreated)
	var otherConv conversations.ConversationCreatedResponse
	hubfixture.Decode(t, otherCreated, &otherConv)
	otherCancel := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_cancelled",
		Title:     "set sprite pool",
		Arguments: firstRaw,
		Status:    chat.ActionRejected,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/conversations/"+otherConv.Conversation.ID+"/actions", hubfixture.AdminToken, otherCancel), http.StatusOK)

	// Unauthenticated caller cannot cancel an action.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, "invalid-token", chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_unauthorized",
		Arguments: firstRaw,
		Status:    chat.ActionRejected,
	}), http.StatusUnauthorized)
}
