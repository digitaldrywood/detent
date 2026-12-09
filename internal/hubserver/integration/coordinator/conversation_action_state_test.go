package coordinator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/chat"
	convpkg "github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type interruptibleDetails struct {
	*hubfixture.MemoryDetails
	failSubstring []byte
	failedOnce    atomic.Bool
}

func (d *interruptibleDetails) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if len(d.failSubstring) > 0 && bytes.Contains(data, d.failSubstring) && d.failedOnce.CompareAndSwap(false, true) {
		return attachment.ArchiveReference{}, errors.New("injected fallback receipt interruption")
	}
	return d.MemoryDetails.StoreDetail(ctx, organization, data)
}

type interruptibleContents struct {
	*contents
	failSubstring []byte
	failedOnce    atomic.Bool
}

func (c *interruptibleContents) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	if len(c.failSubstring) > 0 && bytes.Contains(content, c.failSubstring) && c.failedOnce.CompareAndSwap(false, true) {
		return attachment.ArchiveReference{}, errors.New("injected publication interruption")
	}
	return c.contents.PublishContent(ctx, organization, content)
}

func TestConversationActionDurableStateAcrossClients(t *testing.T) {
	t.Parallel()
	archive := &interruptibleContents{contents: &contents{objects: map[string][]byte{}}}
	details := &interruptibleDetails{MemoryDetails: hubfixture.NewMemoryDetails()}
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{
		RunDetails: details,
		Conversation: &hubserver.ConversationConfig{
			Enabled:         true,
			Workspace:       t.TempDir(),
			ArchiveContents: archive,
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
	// An undecided proposal payload (as auto-submitted by an older browser without explicit confirmation) is refused without mutating state.
	undecidedEmpty := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_undecided_empty",
		Title:     "set sprite pool",
		Arguments: firstRaw,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, undecidedEmpty), http.StatusUnprocessableEntity)
	undecidedPending := undecidedEmpty
	undecidedPending.RequestID = "req_undecided_pending"
	undecidedPending.Status = chat.ActionPending
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, undecidedPending), http.StatusUnprocessableEntity)

	cancelledAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_cancelled",
		Title:     "set sprite pool",
		Arguments: firstRaw,
		Status:    chat.ActionApproved,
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
		Status:    chat.ActionApproved,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, secondAction), http.StatusOK)

	// Repeat approval after completion is idempotent and does not record a second completion.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, secondAction), http.StatusOK)

	// Client 2 reloads and sees one durable completion for the second proposal.
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundCompleted := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == secondAction.RequestID {
			foundCompleted++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected durable completion message: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundCompleted != 1 {
		t.Fatalf("found %d durable completion messages, want 1", foundCompleted)
	}

	// Client 2 cannot cancel an already-completed proposal.
	cancelCompleted := secondAction
	cancelCompleted.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelCompleted), http.StatusConflict)

	// Concurrent approval and cancellation on the same proposal resolve to exactly one durable outcome
	// that agrees with the mutated sprite pool state.
	racedChange := coordinator.SpriteChange{Revision: 1, Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(false)}}
	racedRaw, err := json.Marshal(racedChange)
	if err != nil {
		t.Fatal(err)
	}
	racedApprove := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_concurrent_race",
		Title:     "set sprite pool",
		Arguments: racedRaw,
		Status:    chat.ActionApproved,
	}
	racedCancel := racedApprove
	racedCancel.Status = chat.ActionRejected
	start := make(chan struct{})
	var wg sync.WaitGroup
	var approveCode, cancelCode int
	var approveBody, cancelBody string
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		resp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, racedApprove)
		approveCode, approveBody = resp.Code, resp.Body.String()
	}()
	go func() {
		defer wg.Done()
		<-start
		resp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, racedCancel)
		cancelCode, cancelBody = resp.Code, resp.Body.String()
	}()
	close(start)
	wg.Wait()
	if (approveCode == http.StatusOK) == (cancelCode == http.StatusOK) {
		t.Fatalf("expected exactly one concurrent winner: approve=%d (%s) cancel=%d (%s)", approveCode, approveBody, cancelCode, cancelBody)
	}
	if approveCode != http.StatusOK && approveCode != http.StatusConflict {
		t.Fatalf("unexpected concurrent approve status=%d (%s)", approveCode, approveBody)
	}
	if cancelCode != http.StatusOK && cancelCode != http.StatusConflict {
		t.Fatalf("unexpected concurrent cancel status=%d (%s)", cancelCode, cancelBody)
	}
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	wantStatus := string(chat.ActionRejected)
	wantDelivery := convpkg.DeliveryRejected
	wantRevision := int64(1)
	wantShared := true
	if approveCode == http.StatusOK {
		wantStatus = string(chat.ActionSucceeded)
		wantDelivery = convpkg.DeliveryCompleted
		wantRevision = 2
		wantShared = false
	}
	foundRaced := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == racedApprove.RequestID {
			foundRaced++
			if data["operator_action_status"] != wantStatus || message.Delivery != wantDelivery {
				t.Fatalf("concurrent race transcript mismatch: data=%#v delivery=%q, want status=%q delivery=%q", data, message.Delivery, wantStatus, wantDelivery)
			}
		}
	}
	if foundRaced != 1 {
		t.Fatalf("found %d durable messages for concurrent race, want 1", foundRaced)
	}
	var pool struct {
		Revision          int64 `json:"revision"`
		ShareIdleCapacity bool  `json:"share_idle_capacity"`
	}
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &pool)
	if pool.Revision != wantRevision || pool.ShareIdleCapacity != wantShared {
		t.Fatalf("sprite pool state %+v disagrees with winning decision (want revision=%d share_idle_capacity=%t)", pool, wantRevision, wantShared)
	}

	// Reusing a completed request ID with different arguments (without a stored proposal) conflicts even when message data is archived.
	differentChange := coordinator.SpriteChange{Revision: wantRevision, Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(!wantShared)}}
	differentRaw, err := json.Marshal(differentChange)
	if err != nil {
		t.Fatal(err)
	}
	differentPayloadSameRequestID := secondAction
	differentPayloadSameRequestID.Arguments = differentRaw
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, differentPayloadSameRequestID), http.StatusConflict)

	// Commit one mutation, interrupt completion publication, then verify the very first reload agrees with the committed mutation without another POST.
	interruptedChange := coordinator.SpriteChange{Revision: wantRevision, Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(!wantShared)}}
	interruptedRaw, err := json.Marshal(interruptedChange)
	if err != nil {
		t.Fatal(err)
	}
	interruptedAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_interrupted_publish",
		Title:     "set sprite pool",
		Arguments: interruptedRaw,
		Status:    chat.ActionApproved,
	}
	archive.failSubstring = []byte(`"operator_action_result":"req_interrupted_publish","operator_action_status":"succeeded"`)
	interruptedResp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, interruptedAction)
	if interruptedResp.Code == http.StatusOK {
		t.Fatalf("expected injected publication interruption to fail initial POST, got 200 (%s)", interruptedResp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatal("expected publication interruption to trigger once")
	}

	// The very first reload after interrupted publication observes completion from the durable receipt without requiring another POST.
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundInterruptedFirstReload := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == interruptedAction.RequestID {
			foundInterruptedFirstReload++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected first-reload message after interrupted publication: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundInterruptedFirstReload != 1 {
		t.Fatalf("found %d messages on first reload after interrupted publication, want 1", foundInterruptedFirstReload)
	}
	pool = struct {
		Revision          int64 `json:"revision"`
		ShareIdleCapacity bool  `json:"share_idle_capacity"`
	}{}
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &pool)
	if pool.Revision != wantRevision+1 || pool.ShareIdleCapacity != !wantShared {
		t.Fatalf("sprite pool on first reload = %+v, want revision=%d share_idle_capacity=%t (exactly one mutation)", pool, wantRevision+1, !wantShared)
	}

	// Cancellation against the committed action conflicts, and a retry POST finalizes idempotently without executing a second mutation.
	cancelInterrupted := interruptedAction
	cancelInterrupted.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelInterrupted), http.StatusConflict)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, interruptedAction), http.StatusOK)

	// Reloading after idempotent retry still shows one completed message and exactly one mutation on the sprite pool.
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundInterruptedCompleted := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == interruptedAction.RequestID {
			foundInterruptedCompleted++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected recovered completion message: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundInterruptedCompleted != 1 {
		t.Fatalf("found %d recovered completion messages, want 1", foundInterruptedCompleted)
	}
	pool = struct {
		Revision          int64 `json:"revision"`
		ShareIdleCapacity bool  `json:"share_idle_capacity"`
	}{}
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &pool)
	if pool.Revision != wantRevision+1 || pool.ShareIdleCapacity != !wantShared {
		t.Fatalf("sprite pool after recovery = %+v, want revision=%d share_idle_capacity=%t (exactly one mutation)", pool, wantRevision+1, !wantShared)
	}

	// Interrupt BOTH completion publication AND fallback receipt persistence after Execute commits,
	// simulating a crash between mutation commit and completion recording.
	bothInterruptedChange := coordinator.SpriteChange{Revision: wantRevision + 1, Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(wantShared)}}
	bothInterruptedRaw, err := json.Marshal(bothInterruptedChange)
	if err != nil {
		t.Fatal(err)
	}
	bothInterruptedAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_interrupted_both",
		Title:     "set sprite pool",
		Arguments: bothInterruptedRaw,
		Status:    chat.ActionApproved,
	}
	archive.failedOnce.Store(false)
	archive.failSubstring = []byte(`"operator_action_result":"req_interrupted_both","operator_action_status":"succeeded"`)
	details.failedOnce.Store(false)
	details.failSubstring = []byte("Sprite pool lifecycle requested")
	bothInterruptedResp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, bothInterruptedAction)
	if bothInterruptedResp.Code == http.StatusOK {
		t.Fatalf("expected dual interruption to fail initial POST, got 200 (%s)", bothInterruptedResp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatal("expected completion publication interruption to trigger once")
	}
	if !details.failedOnce.Load() {
		t.Fatal("expected fallback receipt interruption to trigger once")
	}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Organization(), corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.Receipt(t.Context(), conversations.ActionReceiptActor(conv.Conversation.ID), conversations.ActionReceiptOperation, bothInterruptedAction.RequestID)
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("expected no fallback conversation.action receipt after dual interruption, got err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The very first reload reconciles the pending claim against the mutation owner's committed receipt.
	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundBothFirstReload := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == bothInterruptedAction.RequestID {
			foundBothFirstReload++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected first-reload message after dual interruption: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundBothFirstReload != 1 {
		t.Fatalf("found %d messages on first reload after dual interruption, want 1", foundBothFirstReload)
	}
	pool = struct {
		Revision          int64 `json:"revision"`
		ShareIdleCapacity bool  `json:"share_idle_capacity"`
	}{}
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &pool)
	if pool.Revision != wantRevision+2 || pool.ShareIdleCapacity != wantShared {
		t.Fatalf("sprite pool on first reload after dual interruption = %+v, want revision=%d share_idle_capacity=%t (exactly one mutation)", pool, wantRevision+2, wantShared)
	}

	// Cancellation conflicts and repeat approval heals idempotently without a second mutation.
	cancelBoth := bothInterruptedAction
	cancelBoth.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelBoth), http.StatusConflict)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, bothInterruptedAction), http.StatusOK)
	pool = struct {
		Revision          int64 `json:"revision"`
		ShareIdleCapacity bool  `json:"share_idle_capacity"`
	}{}
	hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &pool)
	if pool.Revision != wantRevision+2 || pool.ShareIdleCapacity != wantShared {
		t.Fatalf("sprite pool after dual-interruption recovery = %+v, want revision=%d share_idle_capacity=%t (exactly one mutation)", pool, wantRevision+2, wantShared)
	}

	// Interrupt BOTH completion publication AND fallback receipt persistence after an add_comment commits,
	// then verify the very first reload reconciles from the work-item owner and exactly one comment is stored.
	createdItemResp := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", hubfixture.AdminToken, tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "req_create_comment_target"},
		Title:    "Durable comment target",
		Body:     "## Acceptance criteria\nRecord one comment durably.\n\n## Must not break\nKeep comment scoping.\n\n## How we know it worked\nReload shows completion and one comment.",
		State:    "Todo",
	})
	hubfixture.RequireStatus(t, createdItemResp, http.StatusOK)
	var createdItem tracker.NativeIssue
	hubfixture.Decode(t, createdItemResp, &createdItem)
	commentItemID := string(createdItem.WorkItemID)
	commentBody := "Durable comment after interrupted publication"
	commentRaw, err := json.Marshal(operatortool.WorkArguments{
		ProjectID:  string(f.Project.ID),
		Identifier: commentItemID,
		Body:       &commentBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	commentAction := chat.Action{
		Kind:      chat.ActionKind(operatortool.AddComment),
		ProjectID: string(f.Project.ID),
		IssueID:   commentItemID,
		RequestID: "req_add_comment_interrupted",
		Title:     "add comment",
		Arguments: commentRaw,
		Status:    chat.ActionApproved,
	}
	archive.failedOnce.Store(false)
	archive.failSubstring = []byte(`"operator_action_result":"req_add_comment_interrupted","operator_action_status":"succeeded"`)
	details.failedOnce.Store(false)
	details.failSubstring = []byte("Comment added.")
	commentResp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, commentAction)
	if commentResp.Code == http.StatusOK {
		t.Fatalf("expected dual interruption to fail initial add_comment POST, got 200 (%s)", commentResp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatal("expected add_comment completion publication interruption to trigger once")
	}
	if !details.failedOnce.Load() {
		t.Fatal("expected add_comment fallback receipt interruption to trigger once")
	}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Organization(), corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.Receipt(t.Context(), conversations.ActionReceiptActor(conv.Conversation.ID), conversations.ActionReceiptOperation, commentAction.RequestID)
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("expected no fallback conversation.action receipt for add_comment after dual interruption, got err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundCommentFirstReload := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == commentAction.RequestID {
			foundCommentFirstReload++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected first-reload message for add_comment after dual interruption: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundCommentFirstReload != 1 {
		t.Fatalf("found %d messages on first reload for add_comment after dual interruption, want 1", foundCommentFirstReload)
	}

	cancelComment := commentAction
	cancelComment.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelComment), http.StatusConflict)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, commentAction), http.StatusOK)

	commentsResp := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+commentItemID+"/comments", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, commentsResp, http.StatusOK)
	var commentsPage tracker.Page[tracker.NativeComment]
	hubfixture.Decode(t, commentsResp, &commentsPage)
	if len(commentsPage.Items) != 1 || commentsPage.Items[0].Body != commentBody {
		t.Fatalf("stored comments after add_comment recovery = %+v, want 1 comment with body %q", commentsPage.Items, commentBody)
	}

	// Interrupt BOTH completion publication AND fallback receipt persistence after a file_issue commits,
	// then verify the very first reload reconciles from the issue-creation receipt and exactly one issue is created.
	fileIssueTitle := "Provision nightly artifact cleanup"
	fileIssueRaw, err := json.Marshal(operatortool.FileIssueArguments{
		ProjectID:   string(f.Project.ID),
		Title:       fileIssueTitle,
		Description: "## Acceptance criteria\nExpire unreferenced nightly build tarballs after seven days.\n\n## Must not break\nPreserve pinned release bundles.\n\n## How we know it worked\nAutomated retention job prunes expired tarballs without touching release artifacts.",
	})
	if err != nil {
		t.Fatal(err)
	}
	fileIssueAction := chat.Action{
		Kind:      chat.ActionFileIssue,
		ProjectID: string(f.Project.ID),
		RequestID: "req_file_issue_interrupted",
		Title:     "file issue",
		Arguments: fileIssueRaw,
		Status:    chat.ActionApproved,
	}
	archive.failedOnce.Store(false)
	archive.failSubstring = []byte(`"operator_action_result":"req_file_issue_interrupted","operator_action_status":"succeeded"`)
	details.failedOnce.Store(false)
	details.failSubstring = []byte("Issue filed.")
	fileIssueResp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, fileIssueAction)
	if fileIssueResp.Code == http.StatusOK {
		t.Fatalf("expected dual interruption to fail initial file_issue POST, got 200 (%s)", fileIssueResp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatal("expected file_issue completion publication interruption to trigger once")
	}
	if !details.failedOnce.Load() {
		t.Fatal("expected file_issue fallback receipt interruption to trigger once")
	}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Organization(), corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.Receipt(t.Context(), conversations.ActionReceiptActor(conv.Conversation.ID), conversations.ActionReceiptOperation, fileIssueAction.RequestID)
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("expected no fallback conversation.action receipt for file_issue after dual interruption, got err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	snapshotResp = f.Hub.Request(t, http.MethodGet, conversationPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	snapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundFileIssueFirstReload := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == fileIssueAction.RequestID {
			foundFileIssueFirstReload++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected first-reload message for file_issue after dual interruption: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundFileIssueFirstReload != 1 {
		t.Fatalf("found %d messages on first reload for file_issue after dual interruption, want 1", foundFileIssueFirstReload)
	}

	cancelFileIssue := fileIssueAction
	cancelFileIssue.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, cancelFileIssue), http.StatusConflict)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, fileIssueAction), http.StatusOK)

	var workItems []corestore.WorkItem
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Organization(), corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		workItems, err = r.WorkItems(t.Context(), f.Project.ID, 0, 20)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	createdCount := 0
	for _, item := range workItems {
		if item.NativeID == createdItem.WorkItemID {
			continue
		}
		detailResp := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(item.NativeID), hubfixture.AdminToken, nil)
		hubfixture.RequireStatus(t, detailResp, http.StatusOK)
		var detail tracker.NativeIssue
		hubfixture.Decode(t, detailResp, &detail)
		if detail.Title == fileIssueTitle {
			createdCount++
		}
	}
	if len(workItems) != 2 || createdCount != 1 {
		t.Fatalf("stored work items after file_issue recovery = %d (matching %q = %d), want 2 total and 1 created", len(workItems), fileIssueTitle, createdCount)
	}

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

	// Reusing a request ID with differing inputs in a second conversation for the same actor and project
	// never recovers completion from the first conversation's owner receipt on either transcript GET or action POST,
	// and recovers the terminal failure even when failure publication is interrupted.
	otherDiffChange := coordinator.SpriteChange{Revision: wantRevision + 2, Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), ShareIdleCapacity: new(!wantShared)}}
	otherDiffRaw, err := json.Marshal(otherDiffChange)
	if err != nil {
		t.Fatal(err)
	}
	otherDiffAction := chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: bothInterruptedAction.RequestID,
		Title:     "set sprite pool",
		Arguments: otherDiffRaw,
		Status:    chat.ActionApproved,
	}
	archive.failedOnce.Store(false)
	archive.failSubstring = []byte(`"operator_action_result":"req_interrupted_both","operator_action_status":"failed"`)
	otherDiffPath := f.Base + "/conversations/" + otherConv.Conversation.ID
	if otherDiffResp := f.Hub.Request(t, http.MethodPost, otherDiffPath+"/actions", hubfixture.AdminToken, otherDiffAction); otherDiffResp.Code == http.StatusOK {
		t.Fatalf("expected second conversation with differing inputs to fail execution, got 200 (%s)", otherDiffResp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatal("expected failed-decision publication interruption in second conversation to trigger once")
	}
	otherSnapshotResp := f.Hub.Request(t, http.MethodGet, otherDiffPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, otherSnapshotResp, http.StatusOK)
	var otherSnapshot conversations.ConversationSnapshot
	hubfixture.Decode(t, otherSnapshotResp, &otherSnapshot)
	foundOtherFailed := 0
	for _, message := range otherSnapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == otherDiffAction.RequestID {
			foundOtherFailed++
			if data["operator_action_status"] != string(chat.ActionFailed) || message.Delivery != convpkg.DeliveryFailed {
				t.Fatalf("interrupted failed decision must recover to failed without borrowing first receipt: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundOtherFailed != 1 {
		t.Fatalf("found %d messages for shared request ID in second conversation, want 1", foundOtherFailed)
	}
	retryFailedResp := f.Hub.Request(t, http.MethodPost, otherDiffPath+"/actions", hubfixture.AdminToken, otherDiffAction)
	hubfixture.RequireStatus(t, retryFailedResp, http.StatusConflict)
	if !strings.Contains(retryFailedResp.Body.String(), "already failed") {
		t.Fatalf("repeat approval after interrupted failure publication = %q, want already failed conflict", retryFailedResp.Body.String())
	}
	cancelFailed := otherDiffAction
	cancelFailed.Status = chat.ActionRejected
	cancelFailedResp := f.Hub.Request(t, http.MethodPost, otherDiffPath+"/actions", hubfixture.AdminToken, cancelFailed)
	hubfixture.RequireStatus(t, cancelFailedResp, http.StatusConflict)
	if !strings.Contains(cancelFailedResp.Body.String(), "already failed") {
		t.Fatalf("cancel after interrupted failure publication = %q, want already failed conflict", cancelFailedResp.Body.String())
	}
	otherSnapshotResp = f.Hub.Request(t, http.MethodGet, otherDiffPath, hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, otherSnapshotResp, http.StatusOK)
	otherSnapshot = conversations.ConversationSnapshot{}
	hubfixture.Decode(t, otherSnapshotResp, &otherSnapshot)
	foundHealedFailed := 0
	for _, message := range otherSnapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == otherDiffAction.RequestID {
			foundHealedFailed++
			if data["operator_action_status"] != string(chat.ActionFailed) || message.Delivery != convpkg.DeliveryFailed {
				t.Fatalf("healed failed decision mismatch: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundHealedFailed != 1 {
		t.Fatalf("found %d healed failed messages in second conversation, want 1", foundHealedFailed)
	}

	// Unauthenticated caller cannot cancel an action.
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, "invalid-token", chat.Action{
		Kind:      "set_sprite_pool",
		ProjectID: string(f.Project.ID),
		RequestID: "req_unauthorized",
		Arguments: firstRaw,
		Status:    chat.ActionRejected,
	}), http.StatusUnauthorized)
}

type spriteLifecycleTransport func(*http.Request) (*http.Response, error)

func (fn spriteLifecycleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestConversationScaleUpSpritePoolInterruptedRecovery(t *testing.T) {
	t.Parallel()
	archive := &interruptibleContents{contents: &contents{objects: map[string][]byte{}}}
	details := &interruptibleDetails{MemoryDetails: hubfixture.NewMemoryDetails()}
	var lifecycleRequests atomic.Int32
	lifecycleSeen := make(chan struct{}, 4)

	h, project, base := hubfixture.OpenHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Version = "v0.117.99"
		cfg.Hosted.PublicURL = "https://hub.example.test"
		cfg.RunDetails = details
		cfg.Conversation = &hubserver.ConversationConfig{
			Enabled:         true,
			Workspace:       t.TempDir(),
			ArchiveContents: archive,
		}
		cfg.SpritesHTTPClient = &http.Client{
			Transport: spriteLifecycleTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/sprites") {
					lifecycleRequests.Add(1)
					select {
					case lifecycleSeen <- struct{}{}:
					default:
					}
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(strings.NewReader(`{"error":"simulated lifecycle stop"}`)),
						Header:     make(http.Header),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"sprites":[]}`)),
					Header:     make(http.Header),
				}, nil
			}),
		}
	})
	owner := h.User(t, "owner", "owner", "owner@example.test", "", "")

	// Configure organization Sprites token and seed an enabled Sprite pool without triggering lifecycle yet.
	orgBase := hubfixture.OrganizationBase(h.Primary)
	hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, orgBase+"/secrets/fly_sprites_token", map[string]any{
		"idempotency_key": "scale-up-secret",
		"token":           "detent-test/org/tok/SPRITES-SECRET",
	}), http.StatusOK)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), owner.Identity.Subject)
		if err != nil {
			return err
		}
		spriteWriter, ok := w.(postgres.SpriteWriter)
		if !ok {
			return errors.New("tenant writer does not implement SpriteWriter")
		}
		_, err = spriteWriter.PutSpritePool(t.Context(), postgres.SpritePool{
			OrganizationID: h.Primary,
			MinRunners:     1,
			MaxRunners:     1,
			IdleSeconds:    300,
			IsolationTier:  "native-trusted",
			PlacementMode:  "blended",
			ConfiguredBy:   member.PrincipalID,
		}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if lifecycleRequests.Load() != 0 {
		t.Fatalf("lifecycleRequests before scale_up_sprite_pool = %d, want 0", lifecycleRequests.Load())
	}

	created := h.Request(t, owner, http.MethodPost, base+"/conversations", map[string]any{"key": "scale-up-recovery-chat"})
	hubfixture.RequireStatus(t, created, http.StatusCreated)
	var conv conversations.ConversationCreatedResponse
	hubfixture.Decode(t, created, &conv)
	conversationPath := base + "/conversations/" + conv.Conversation.ID
	actionsPath := conversationPath + "/actions"

	scaleUpRaw, err := json.Marshal(coordinator.SpriteChange{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	scaleUpAction := chat.Action{
		Kind:      "scale_up_sprite_pool",
		ProjectID: string(project),
		RequestID: "req_scale_up_interrupted",
		Title:     "scale up sprite pool",
		Arguments: scaleUpRaw,
		Status:    chat.ActionApproved,
	}

	// Interrupt BOTH completion publication AND fallback receipt persistence after Execute commits.
	archive.failSubstring = []byte(`"operator_action_result":"req_scale_up_interrupted","operator_action_status":"succeeded"`)
	details.failSubstring = []byte("Sprite pool lifecycle requested")
	resp := h.Request(t, owner, http.MethodPost, actionsPath, scaleUpAction)
	if resp.Code == http.StatusOK {
		t.Fatalf("expected dual interruption to fail initial scale_up_sprite_pool POST, got 200 (%s)", resp.Body.String())
	}
	if !archive.failedOnce.Load() {
		t.Fatalf("expected completion publication interruption to trigger once; got status=%d body=%s", resp.Code, resp.Body.String())
	}
	if !details.failedOnce.Load() {
		t.Fatal("expected fallback receipt interruption to trigger once")
	}
	if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.Receipt(t.Context(), conversations.ActionReceiptActor(conv.Conversation.ID), conversations.ActionReceiptOperation, scaleUpAction.RequestID)
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("expected no fallback conversation.action receipt after dual interruption, got err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-lifecycleSeen:
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for sprite pool lifecycle request: %v", t.Context().Err())
	}

	// The very first reload reconciles the pending claim against the scale_up_sprite_pool owner receipt.
	snapshotResp := h.Request(t, owner, http.MethodGet, conversationPath, nil)
	hubfixture.RequireStatus(t, snapshotResp, http.StatusOK)
	var snapshot conversations.ConversationSnapshot
	hubfixture.Decode(t, snapshotResp, &snapshot)
	foundCompleted := 0
	for _, message := range snapshot.Messages {
		data, _ := message.Data.(map[string]any)
		if data["operator_action_result"] == scaleUpAction.RequestID {
			foundCompleted++
			if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
				t.Fatalf("unexpected first-reload message for scale_up_sprite_pool: data=%#v delivery=%q", data, message.Delivery)
			}
		}
	}
	if foundCompleted != 1 {
		t.Fatalf("found %d messages on first reload for scale_up_sprite_pool, want 1", foundCompleted)
	}

	// Cancellation conflicts and repeat approval heals idempotently without a second lifecycle request.
	cancelScaleUp := scaleUpAction
	cancelScaleUp.Status = chat.ActionRejected
	hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPost, actionsPath, cancelScaleUp), http.StatusConflict)
	hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPost, actionsPath, scaleUpAction), http.StatusOK)

	if err := h.Service.Close(); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleRequests.Load(); got != 1 {
		t.Fatalf("lifecycle requests after scale_up_sprite_pool recovery = %d, want 1", got)
	}
}

type scaleUpClaimBoundaryRepo struct {
	tenantstore.Repository
	onClaimCommit    func() error
	onCompleteBefore func() error
	onCompleteCommit func() error
}

func (r *scaleUpClaimBoundaryRepo) ReadTenantSnapshot(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, organization, workload, read)
}

func (r *scaleUpClaimBoundaryRepo) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	claimed := false
	completed := false
	err := r.Repository.WriteTenant(ctx, organization, workload, func(w tenantstore.Writer) error {
		sprites, okSprites := w.(postgres.SpriteReader)
		receipts, okReceipts := w.(receiptstore.Writer)
		if !okSprites || !okReceipts {
			return write(w)
		}
		return write(scaleUpClaimBoundaryWriter{
			Writer:           w,
			SpriteReader:     sprites,
			receipts:         receipts,
			claimed:          &claimed,
			completed:        &completed,
			onCompleteBefore: r.onCompleteBefore,
		})
	})
	if err == nil && claimed && r.onClaimCommit != nil {
		return r.onClaimCommit()
	}
	if err == nil && completed && r.onCompleteCommit != nil {
		return r.onCompleteCommit()
	}
	return err
}

type scaleUpClaimBoundaryWriter struct {
	tenantstore.Writer
	postgres.SpriteReader
	receipts         receiptstore.Writer
	claimed          *bool
	completed        *bool
	onCompleteBefore func() error
}

func (w scaleUpClaimBoundaryWriter) ClaimReceipt(ctx context.Context, record receiptstore.Record) (receiptstore.Record, bool, error) {
	stored, ok, err := w.receipts.ClaimReceipt(ctx, record)
	if err == nil && ok && record.Operation == "scale_up_sprite_pool" {
		*w.claimed = true
	}
	return stored, ok, err
}

func (w scaleUpClaimBoundaryWriter) CompleteReceipt(ctx context.Context, record receiptstore.Record) (receiptstore.Record, error) {
	if record.Operation == "scale_up_sprite_pool" && w.onCompleteBefore != nil {
		if err := w.onCompleteBefore(); err != nil {
			return receiptstore.Record{}, err
		}
	}
	stored, err := w.receipts.CompleteReceipt(ctx, record)
	if err == nil && record.Operation == "scale_up_sprite_pool" {
		*w.completed = true
	}
	return stored, err
}

func (w scaleUpClaimBoundaryWriter) AbandonReceipt(ctx context.Context, actor, operation, key, hash string) error {
	return w.receipts.AbandonReceipt(ctx, actor, operation, key, hash)
}

func TestScaleUpSpritePoolCommitDispatchBoundary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mode string
	}{
		{name: "uncertain_claim_commit_error", mode: "uncertain_claim"},
		{name: "interrupted_between_claim_commit_and_dispatch", mode: "cancel_before_dispatch"},
		{name: "prepare_receipt_failed_before_dispatch", mode: "prepare_fail"},
		{name: "uncertain_complete_commit_error", mode: "uncertain_complete"},
		{name: "complete_receipt_failed_after_dispatch", mode: "complete_fail"},
		{name: "concurrent_overlap_during_dispatch", mode: "concurrent_overlap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			details := &interruptibleDetails{MemoryDetails: hubfixture.NewMemoryDetails()}
			var spritePOSTs atomic.Int32
			h, project, base := hubfixture.OpenHostedSecurity(t, func(cfg *hubfixture.Config) {
				cfg.Version = "v0.117.99"
				cfg.Hosted.PublicURL = "https://hub.example.test"
				cfg.RunDetails = details
				cfg.Conversation = &hubserver.ConversationConfig{
					Enabled:         true,
					Workspace:       t.TempDir(),
					ArchiveContents: &contents{objects: map[string][]byte{}},
				}
				cfg.SpritesHTTPClient = &http.Client{
					Transport: spriteLifecycleTransport(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/sprites") {
							spritePOSTs.Add(1)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(`{"sprites":[]}`)),
							Header:     make(http.Header),
						}, nil
					}),
				}
			})
			owner := h.User(t, "owner", "owner", "owner@example.test", "", "")

			orgBase := hubfixture.OrganizationBase(h.Primary)
			hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, orgBase+"/secrets/fly_sprites_token", map[string]any{
				"idempotency_key": "scale-up-boundary-secret",
				"token":           "detent-test/org/tok/SPRITES-SECRET",
			}), http.StatusOK)

			var actorID, membershipID, credHash string
			if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				member, err := w.AccessMember(t.Context(), owner.Identity.Subject)
				if err != nil {
					return err
				}
				cred, err := w.AccessCredential(t.Context(), member.PrincipalID)
				if err != nil {
					return err
				}
				actorID = member.PrincipalID
				membershipID = member.MembershipID
				credHash = cred.Hash
				spriteWriter, ok := w.(postgres.SpriteWriter)
				if !ok {
					return errors.New("tenant writer does not implement SpriteWriter")
				}
				_, err = spriteWriter.PutSpritePool(t.Context(), postgres.SpritePool{
					OrganizationID: h.Primary,
					MinRunners:     1,
					MaxRunners:     1,
					IdleSeconds:    300,
					IsolationTier:  "native-trusted",
					PlacementMode:  "blended",
					ConfiguredBy:   member.PrincipalID,
				}, 0)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			var dispatches atomic.Int32
			var injected atomic.Bool
			reqCtx, cancelReq := context.WithCancel(t.Context())
			defer cancelReq()

			wrappedRepo := &scaleUpClaimBoundaryRepo{
				Repository: h.Repository,
				onClaimCommit: func() error {
					if tc.mode != "uncertain_claim" && tc.mode != "cancel_before_dispatch" {
						return nil
					}
					if !injected.CompareAndSwap(false, true) {
						return nil
					}
					if tc.mode == "uncertain_claim" {
						return errors.New("simulated uncertain claim commit error")
					}
					cancelReq()
					return nil
				},
				onCompleteBefore: func() error {
					if tc.mode != "complete_fail" {
						return nil
					}
					if !injected.CompareAndSwap(false, true) {
						return nil
					}
					return errors.New("simulated post-dispatch complete receipt failure")
				},
				onCompleteCommit: func() error {
					if tc.mode != "uncertain_complete" {
						return nil
					}
					if !injected.CompareAndSwap(false, true) {
						return nil
					}
					return errors.New("simulated uncertain complete commit error")
				},
			}
			newSpriteOps := func() *projectops.SpriteService {
				return projectops.NewSprites(projectops.SpriteDeps{
					Repository:       wrappedRepo,
					AccessRepository: h.Repository,
					Clock:            h.Config.Clock,
					Logger:           h.Config.Logger,
					Version:          h.Config.Version,
					HostedEnabled:    true,
					HostedPublicURL:  h.Config.Hosted.PublicURL,
					SecretKeys:       h.Config.SecretKeys,
					API:              h.Service,
					Auth:             h.Service,
					Secrets:          h.Service,
					Budget:           h.Service,
					Placement:        h.Service,
					Runtime:          h.Service,
				})
			}
			ops := newSpriteOps()
			scope := hubscope.NativeScope{
				Organization:       h.Primary,
				Project:            project,
				RequireHostedAdmin: true,
				Credential: hubapi.APICredential{
					ID:               actorID,
					Hash:             credHash,
					Scope:            hubapi.APIScopeAdmin,
					SessionHash:      apikey.HashToken(owner.Token),
					Hosted:           owner.Identity.Hosted,
					HostedRole:       "owner",
					HostedMembership: membershipID,
					HostedPrincipal:  actorID,
				},
			}
			key := "req_scale_up_" + tc.name
			command := tracker.Mutation{IdempotencyKey: key}
			input := coordinator.SpriteChange{Revision: 1}
			dispatch := func(context.Context, hubscope.NativeScope) {
				dispatches.Add(1)
			}

			switch tc.mode {
			case "prepare_fail":
				details.failSubstring = []byte("true")
				if err := ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, dispatch); err == nil {
					t.Fatal("expected PrepareReceipt failure before dispatch to return an error")
				}
				if !details.failedOnce.Load() {
					t.Fatal("expected PrepareReceipt detail store failure to trigger once")
				}
				if got := dispatches.Load(); got != 0 {
					t.Fatalf("dispatches after pre-dispatch PrepareReceipt failure = %d, want 0", got)
				}
				if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
					_, err := r.Receipt(t.Context(), actorID, "scale_up_sprite_pool", key)
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("expected no scale_up_sprite_pool receipt after pre-dispatch PrepareReceipt failure, got err=%v", err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			case "uncertain_claim":
				if err := ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, dispatch); err != nil {
					t.Fatalf("ExecuteSpritePoolScaleUpCommand with uncertain claim commit failed: %v", err)
				}
				if !injected.Load() {
					t.Fatal("expected uncertain claim commit hook to trigger")
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after uncertain claim commit = %d, want 1", got)
				}
			case "cancel_before_dispatch":
				err := ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, dispatch)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("ExecuteSpritePoolScaleUpCommand interrupted before dispatch = %v, want context.Canceled", err)
				}
				if !injected.Load() {
					t.Fatal("expected pre-dispatch interruption hook to trigger")
				}
				if got := dispatches.Load(); got != 0 {
					t.Fatalf("dispatches before recovery = %d, want 0", got)
				}
				// Verify pre-dispatch cancelled claim was abandoned (not falsely completed).
				if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
					_, err := r.Receipt(t.Context(), actorID, "scale_up_sprite_pool", key)
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("expected abandoned receipt after pre-dispatch cancellation, got err=%v", err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// Recover through a newly constructed SpriteService over the same database (matching projectSpriteOps()).
				if err := newSpriteOps().ExecuteSpritePoolScaleUpCommand(t.Context(), scope, command, input, 1, nil, dispatch); err != nil {
					t.Fatalf("recovery ExecuteSpritePoolScaleUpCommand failed: %v", err)
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after recovery = %d, want 1", got)
				}
			case "uncertain_complete":
				if err := ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, dispatch); err != nil {
					t.Fatalf("ExecuteSpritePoolScaleUpCommand with uncertain complete commit failed: %v", err)
				}
				if !injected.Load() {
					t.Fatal("expected uncertain complete commit hook to trigger")
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after uncertain complete commit = %d, want 1", got)
				}
			case "complete_fail":
				if err := ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, dispatch); err != nil {
					t.Fatalf("ExecuteSpritePoolScaleUpCommand with post-dispatch CompleteReceipt failure returned error: %v", err)
				}
				if !injected.Load() {
					t.Fatal("expected post-dispatch CompleteReceipt failure hook to trigger")
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after post-dispatch CompleteReceipt failure = %d, want 1", got)
				}
				if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
					rec, err := r.Receipt(t.Context(), actorID, "scale_up_sprite_pool", key)
					if err != nil {
						return err
					}
					if !rec.ResponsePending {
						t.Fatalf("expected pending receipt after definite CompleteReceipt failure, got pending=%v", rec.ResponsePending)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				// Replaying the command through a newly constructed SpriteService over the same database
				// reconciles the already-dispatched outcome durably without a second dispatch.
				if err := newSpriteOps().ExecuteSpritePoolScaleUpCommand(t.Context(), scope, command, input, 1, nil, dispatch); err != nil {
					t.Fatalf("reconciling replay ExecuteSpritePoolScaleUpCommand failed: %v", err)
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after reconciling replay = %d, want 1", got)
				}
			case "concurrent_overlap":
				scaleUpRaw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				bound, err := (mutation.Metadata{
					PrincipalID:    actorID,
					OrganizationID: string(h.Primary),
					ProjectID:      string(project),
					Action:         "scale_up_sprite_pool",
					Source:         "chat",
					Confirmation:   "explicit",
				}).Bind(key, scaleUpRaw)
				if err != nil {
					t.Fatal(err)
				}
				key = bound.RetryIdentity
				command = tracker.Mutation{IdempotencyKey: key}

				created := h.Request(t, owner, http.MethodPost, base+"/conversations", map[string]any{"key": "scale-up-overlap-chat"})
				hubfixture.RequireStatus(t, created, http.StatusCreated)
				var conv conversations.ConversationCreatedResponse
				hubfixture.Decode(t, created, &conv)
				conversationPath := base + "/conversations/" + conv.Conversation.ID
				actionsPath := conversationPath + "/actions"
				scaleUpAction := chat.Action{
					Kind:      "scale_up_sprite_pool",
					ProjectID: string(project),
					RequestID: "req_scale_up_" + tc.name,
					Title:     "scale up sprite pool",
					Arguments: scaleUpRaw,
					Status:    chat.ActionApproved,
				}

				dispatchStarted := make(chan struct{})
				releaseDispatch := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseDispatch) }) }
				t.Cleanup(release)

				blockingDispatch := func(context.Context, hubscope.NativeScope) {
					if dispatches.Add(1) == 1 {
						close(dispatchStarted)
						<-releaseDispatch
					}
				}
				firstDone := make(chan error, 1)
				go func() {
					firstDone <- ops.ExecuteSpritePoolScaleUpCommand(reqCtx, scope, command, input, 1, nil, blockingDispatch)
				}()
				select {
				case <-dispatchStarted:
				case err := <-firstDone:
					t.Fatalf("first scale_up_sprite_pool exited before entering dispatch: %v", err)
				case <-t.Context().Done():
					t.Fatalf("timed out waiting for first dispatch to start: %v", t.Context().Err())
				}

				// While the first service is still inside dispatch, an overlapping approval through
				// the conversation HTTP endpoint receives 409 without dispatching a second time or
				// marking the conversation card terminally failed.
				overlapResp := h.Request(t, owner, http.MethodPost, actionsPath, scaleUpAction)
				hubfixture.RequireStatus(t, overlapResp, http.StatusConflict)
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches during overlapping scale-up = %d, want 1", got)
				}
				if got := spritePOSTs.Load(); got != 0 {
					t.Fatalf("unexpected second sprite lifecycle POST during overlap = %d, want 0", got)
				}

				inFlightReload := h.Request(t, owner, http.MethodGet, conversationPath, nil)
				hubfixture.RequireStatus(t, inFlightReload, http.StatusOK)
				var inFlightSnapshot conversations.ConversationSnapshot
				hubfixture.Decode(t, inFlightReload, &inFlightSnapshot)
				foundPending := 0
				for _, message := range inFlightSnapshot.Messages {
					data, _ := message.Data.(map[string]any)
					if data["operator_action_result"] == scaleUpAction.RequestID {
						foundPending++
						if data["operator_action_status"] != string(chat.ActionPending) || message.Delivery != convpkg.DeliverySending {
							t.Fatalf("unexpected in-flight reload message: data=%#v delivery=%q", data, message.Delivery)
						}
					}
				}
				if foundPending != 1 {
					t.Fatalf("found %d messages on in-flight reload, want 1", foundPending)
				}

				release()
				if err := <-firstDone; err != nil {
					t.Fatalf("first ExecuteSpritePoolScaleUpCommand failed after release: %v", err)
				}
				if got := dispatches.Load(); got != 1 {
					t.Fatalf("dispatches after first ExecuteSpritePoolScaleUpCommand finished = %d, want 1", got)
				}

				// Once the single dispatch finishes, reloading the conversation shows completion.
				completedReload := h.Request(t, owner, http.MethodGet, conversationPath, nil)
				hubfixture.RequireStatus(t, completedReload, http.StatusOK)
				var completedSnapshot conversations.ConversationSnapshot
				hubfixture.Decode(t, completedReload, &completedSnapshot)
				foundCompleted := 0
				for _, message := range completedSnapshot.Messages {
					data, _ := message.Data.(map[string]any)
					if data["operator_action_result"] == scaleUpAction.RequestID {
						foundCompleted++
						if data["operator_action_status"] != string(chat.ActionSucceeded) || message.Delivery != convpkg.DeliveryCompleted {
							t.Fatalf("unexpected post-completion reload message: data=%#v delivery=%q", data, message.Delivery)
						}
					}
				}
				if foundCompleted != 1 {
					t.Fatalf("found %d messages on post-completion reload, want 1", foundCompleted)
				}

				cancelScaleUp := scaleUpAction
				cancelScaleUp.Status = chat.ActionRejected
				hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPost, actionsPath, cancelScaleUp), http.StatusConflict)
				hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPost, actionsPath, scaleUpAction), http.StatusOK)
				if got := spritePOSTs.Load(); got != 0 {
					t.Fatalf("unexpected sprite lifecycle POST on healed repeat approval = %d, want 0", got)
				}
			}

			// Verify receipt is now durably completed and replay does not dispatch a second time.
			if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
				rec, err := r.Receipt(t.Context(), actorID, "scale_up_sprite_pool", key)
				if err != nil {
					return err
				}
				if rec.ResponseClaimed || rec.ResponsePending {
					t.Fatalf("expected completed receipt after dispatch, got claimed=%v pending=%v", rec.ResponseClaimed, rec.ResponsePending)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := newSpriteOps().ExecuteSpritePoolScaleUpCommand(t.Context(), scope, command, input, 1, nil, dispatch); err != nil {
				t.Fatalf("replay ExecuteSpritePoolScaleUpCommand failed: %v", err)
			}
			if got := dispatches.Load(); got != 1 {
				t.Fatalf("dispatches after replay = %d, want 1", got)
			}
		})
	}
}
