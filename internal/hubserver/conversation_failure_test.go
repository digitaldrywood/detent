package hubserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

// This file covers plan task O02: delivery failures, authorization changes
// and recovery. Every case asserts the durable state a restart would read
// back, not only the response, because the contract's promise is that a
// control never targets the wrong turn and a mutation is never replayed
// blindly. Cases already proven elsewhere are cited in the report rather
// than repeated here.

// conversationOperatorToken issues an operator token with a grant on the
// fixture's project and returns the bearer token and its principal id, so a
// test can act as a human actor and then revoke that actor.
func conversationOperatorToken(t *testing.T, f nativeFixture, name string) (token string, principal string) {
	t.Helper()
	created := conversationFixturePrincipal(t, f, name)
	return created.Token, created.ID
}

// conversationRevokeToken revokes a principal the way an operator removing
// an actor does: the row stays, the credential stops authenticating.
func conversationRevokeToken(t *testing.T, service *Service, principal string) {
	t.Helper()
	if err := service.config.TenantRepository.WriteTenant(t.Context(), service.database.hostedOrganization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RevokeAccessCredential(t.Context(), principal, service.config.Clock())
	}); err != nil {
		t.Fatalf("revoke token %q: %v", principal, err)
	}
}

// command posts an operator command envelope to the fixture's conversation.
func (f *conversationWorkerFixture) command(t *testing.T, token string, command conversation.Command) *httptest.ResponseRecorder {
	t.Helper()
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/conversations/"+f.record.ID+"/commands", token, command)
}

// generation captures the worker identity the fixture currently drives so a
// replaced attempt can still issue its late calls.
type conversationGeneration struct {
	lease   tracker.NativeLease
	attempt string
	run     string
}

func (f *conversationWorkerFixture) generation() conversationGeneration {
	return conversationGeneration{lease: f.lease, attempt: f.attempt, run: f.run}
}

// as runs body with the fixture pointed at an earlier generation, then
// restores the current one. It is how a replaced worker's late calls are
// driven through the same helpers.
func (f *conversationWorkerFixture) as(generation conversationGeneration, body func()) {
	current := f.generation()
	defer func() { f.lease, f.attempt, f.run = current.lease, current.attempt, current.run }()
	f.lease, f.attempt, f.run = generation.lease, generation.attempt, generation.run
	body()
}

func (f *conversationWorkerFixture) restart(t *testing.T) {
	t.Helper()
	service := tfConvReopenConversationService(t, f.service, func(cfg *Config) {
		cfg.Conversation = &ConversationConfig{Enabled: true, QuestionTimeout: time.Hour, ArchiveContents: f.chat.Store.Contents}
	})
	f.service = service
	f.chat = service.conversations
	if f.chat == nil {
		t.Fatal("the reopened hub must keep the conversation product enabled")
	}
}

// requireConversationDelivery asserts the durable delivery of a message and
// of the receipt that mirrors it.
func requireConversationDelivery(t *testing.T, f *conversationWorkerFixture, message conversationMessageRecord, key string, want conversation.Delivery) {
	t.Helper()
	if got := f.messages(t)[message.ID].Delivery; got != want {
		t.Fatalf("%s delivery = %q, want %q", key, got, want)
	}
	if got := f.receipt(t, key).Status; got != want {
		t.Fatalf("%s receipt status = %q, want %q", key, got, want)
	}
}

// TestConversationReplacedLeaseKeepsControlsOnTheirOwnAttempt covers the
// replaced-lease case: worker A binds attempt 1 and is handed two controls,
// its lease is released and worker B claims attempt 2. Nothing A was handed
// is replayed: both controls become unknown for the user to retry
// explicitly, the message queued after the release reaches B as a fresh
// delivery, and every late call from A is stale_execution.
func TestConversationReplacedLeaseKeepsControlsOnTheirOwnAttempt(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t,
		map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"},
		map[string]any{"type": "question_opened", "request_id": "req-1", "thread_id": "thread-1", "turn_id": "turn-1", "prompts": []map[string]any{{"id": "q", "question": "Continue?"}}},
	), http.StatusAccepted)
	question := f.questions(t)[0]
	steer := f.queue(t, conversation.MessageText, "steer-a", "Also update the docs", nil)
	answer := f.queue(t, conversation.MessageAnswer, "answer-a", "", map[string]any{"question_id": question.ID, "answers": map[string][]string{"q": {"yes"}}})
	requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)
	requireConversationDelivery(t, f, steer, "steer-a", conversation.DeliverySending)
	requireConversationDelivery(t, f, answer, "answer-a", conversation.DeliverySending)
	replaced := f.generation()

	// The lease is released without an unbind: the hub settles the execution
	// itself rather than waiting for a worker that may never come back.
	f.release(t)
	if record := f.load(t); record.Execution.Status != conversation.ExecutionInterrupted || record.Execution.Error != conversationLeaseLostError {
		t.Fatalf("execution after release = %#v", record.Execution)
	}
	// A control that was handed to the worker is never replayed, whatever
	// its kind.
	requireConversationDelivery(t, f, answer, "answer-a", conversation.DeliveryUnknown)
	requireConversationDelivery(t, f, steer, "steer-a", conversation.DeliveryUnknown)
	// A control accepted after the release was never handed out, so it is
	// still queued for the replacement attempt.
	waiting := f.queue(t, conversation.MessageText, "steer-b", "And check the docs", nil)
	requireConversationDelivery(t, f, waiting, "steer-b", conversation.DeliveryQueued)
	questions := f.questions(t)
	if len(questions) == 0 {
		t.Fatal("expected a question")
	}
	if got := questions[0].Status; got != conversation.QuestionExpired {
		t.Fatalf("question status = %q, want expired", got)
	}

	f.claim(t)
	response := f.bind(t, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var bound workerBindResponse
	decodeHubResponse(t, response, &bound)
	if len(bound.Pending) != 1 || bound.Pending[0].MessageID != waiting.ID {
		t.Fatalf("pending for the replacement attempt = %#v, want only %s", bound.Pending, waiting.ID)
	}
	if bound.Pending[0].Expected.AttemptID != f.attempt {
		t.Fatalf("expected attempt = %q, want the replacement %q", bound.Pending[0].Expected.AttemptID, f.attempt)
	}
	// The still-queued control is handed to B as a fresh delivery. What A
	// was already handed stays unknown and is never handed out again.
	if got := f.messages(t)[waiting.ID]; got.Delivery != conversation.DeliverySending || got.AttemptID != f.attempt {
		t.Fatalf("handed control = %#v, want sending for %s", got, f.attempt)
	}
	requireConversationDelivery(t, f, answer, "answer-a", conversation.DeliveryUnknown)
	requireConversationDelivery(t, f, steer, "steer-a", conversation.DeliveryUnknown)

	t.Run("the replaced worker cannot reach the new turn", func(t *testing.T) {
		before := f.load(t)
		f.as(replaced, func() {
			requireConversationErrorCode(t, f.controls(t, 0, 0), http.StatusConflict, "stale_execution")
			requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "item-late", "text": "late"}), http.StatusConflict, "stale_execution")
			requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "control_result", "key": "steer-a", "status": "delivered"}), http.StatusConflict, "stale_execution")
		})
		after := f.load(t)
		if after.EventSeq != before.EventSeq || after.Revision != before.Revision {
			t.Fatalf("a rejected call changed state: seq %d->%d revision %d->%d", before.EventSeq, after.EventSeq, before.Revision, after.Revision)
		}
		if got := f.messages(t)[waiting.ID]; got.Delivery != conversation.DeliverySending || got.AttemptID != f.attempt {
			t.Fatalf("control after the replaced worker's calls = %#v", got)
		}
	})
}

// TestConversationRevokedActorMidFlight covers a command that was accepted
// while its actor was authorized and whose actor is revoked before the
// worker polls. Delivering it afterwards is the deliberate rule, not an
// oversight: acceptance is durable and the audit records who sent it, so the
// hub does not try to recall a control the provider may already have seen.
// The actor's later requests and streams are denied instead.
// Worker-token revocation is the other half of
// that rule and still refuses the write; see
// TestConversationRevokedWorkerToken.
func TestConversationRevokedActorMidFlight(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	operator, principal := conversationOperatorToken(t, f.nativeFixture, "conversation-revoked-actor")
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)

	response := f.command(t, operator, conversation.Command{Key: "op-1", Kind: conversation.CommandMessage, Text: "Also update the docs"})
	requireNativeStatus(t, response, http.StatusOK)
	var receipt conversation.Receipt
	decodeHubResponse(t, response, &receipt)
	if receipt.Status != conversation.DeliveryQueued || receipt.MessageID == "" {
		t.Fatalf("receipt = %#v", receipt)
	}

	conversationRevokeToken(t, f.service, principal)

	t.Run("the accepted control is still delivered", func(t *testing.T) {
		response := f.controls(t, 0, 0)
		requireNativeStatus(t, response, http.StatusOK)
		var page workerControlsResponse
		decodeHubResponse(t, response, &page)
		if len(page.Controls) != 1 || page.Controls[0].Key != "op-1" || page.Controls[0].Text != "Also update the docs" {
			t.Fatalf("controls = %#v, want the accepted command", page.Controls)
		}
		if got := f.messages(t)[receipt.MessageID].Delivery; got != conversation.DeliverySending {
			t.Fatalf("delivery = %q, want sending", got)
		}
		if got := f.receipt(t, "op-1").Status; got != conversation.DeliverySending {
			t.Fatalf("receipt status = %q, want sending", got)
		}
	})

	t.Run("the revoked actor is denied", func(t *testing.T) {
		before := f.load(t)
		requireConversationErrorCode(t, f.command(t, operator, conversation.Command{Key: "op-2", Kind: conversation.CommandMessage, Text: "And this"}), http.StatusUnauthorized, "unauthorized")
		requireConversationErrorCode(t, performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/conversations/"+f.record.ID+"/events?after=0", operator, nil), http.StatusUnauthorized, "unauthorized")
		requireConversationErrorCode(t, performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/conversations/"+f.record.ID, operator, nil), http.StatusUnauthorized, "unauthorized")
		if after := f.load(t); after.EventSeq != before.EventSeq {
			t.Fatalf("a denied command emitted events: %d -> %d", before.EventSeq, after.EventSeq)
		}
		var commands int
		if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_commands WHERE organization_id=$1 AND conversation_id=$2 AND key = 'op-2'", f.project.OrganizationID, f.record.ID).Scan(&commands); err != nil {
			t.Fatal(err)
		}
		if commands != 0 {
			t.Fatal("a denied command must not reserve its key")
		}
	})
}

// TestConversationRevokedWorkerToken covers losing the runner's own
// credential mid-flight. Unlike operator revocation, which leaves an already
// accepted control on its way, a revoked worker
// token refuses the write outright: the worker endpoints stop accepting its
// calls at once, and because it can no longer renew, the lease expires and
// reconcile settles the execution the same way lease loss does.
func TestConversationRevokedWorkerToken(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t,
		map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"},
		map[string]any{"type": "question_opened", "request_id": "req-1", "thread_id": "thread-1", "turn_id": "turn-1", "prompts": []map[string]any{{"id": "q", "question": "Continue?"}}},
	), http.StatusAccepted)
	question := f.questions(t)[0]
	answer := f.queue(t, conversation.MessageAnswer, "answer-1", "", map[string]any{"question_id": question.ID, "answers": map[string][]string{"q": {"yes"}}})
	text := f.queue(t, conversation.MessageText, "text-1", "Later", nil)
	requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)

	conversationRevokeToken(t, f.service, f.runner.binding.RunnerID)

	t.Run("worker endpoints stop accepting the credential", func(t *testing.T) {
		before := f.load(t)
		requireConversationErrorCode(t, f.controls(t, 0, 0), http.StatusUnauthorized, "unauthorized")
		requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "item-1", "text": "late"}), http.StatusUnauthorized, "unauthorized")
		requireConversationErrorCode(t, f.bind(t, nil), http.StatusUnauthorized, "unauthorized")
		requireConversationErrorCode(t, f.unbind(t, "failed"), http.StatusUnauthorized, "unauthorized")
		if after := f.load(t); after.EventSeq != before.EventSeq || after.Execution.Status != before.Execution.Status {
			t.Fatalf("a denied worker call changed state: %#v -> %#v", before.Execution, after.Execution)
		}
	})

	t.Run("the abandoned execution is reconciled", func(t *testing.T) {
		// A revoked worker cannot renew, so the lease runs out and the hub
		// settles the execution without the worker's cooperation.
		f.advance(11 * time.Minute)
		if err := f.chat.ReconcileExecutions(t.Context()); err != nil {
			t.Fatalf("reconcileExecutions() error = %v", err)
		}
		record := f.load(t)
		if record.Execution.Status != conversation.ExecutionInterrupted || record.Execution.Error != conversationLeaseLostError {
			t.Fatalf("execution = %#v", record.Execution)
		}
		requireConversationDelivery(t, f, answer, "answer-1", conversation.DeliveryUnknown)
		// The text control had already been handed to the worker, so it is
		// unknown rather than re-queued.
		requireConversationDelivery(t, f, text, "text-1", conversation.DeliveryUnknown)
		if got := f.questions(t)[0].Status; got != conversation.QuestionExpired {
			t.Fatalf("question status = %q, want expired", got)
		}
	})
}

// conversationQuestionFixture is a linked conversation whose current attempt
// owns one question in the requested status. The execution is written
// directly because the answer rules are what is under test, not binding.
type conversationQuestionFixture struct {
	conversationAPIFixture
	conversationID string
	questionID     string
}

func newConversationQuestionFixture(t *testing.T, status conversation.QuestionStatus) conversationQuestionFixture {
	t.Helper()
	f := newConversationAPIFixture(t, nil)
	record := f.create(t, f.token, map[string]any{"title": "Questions"}).Conversation
	requireNativeStatus(t, f.link(t, f.token, record.ID, "link", true, "Ask me"), http.StatusOK)
	questionID := conversation.NewQuestionID()
	execution := conversation.Execution{Status: conversation.ExecutionWaitingInput, Owner: conversation.Owner{AttemptID: "att_1", RunID: "run_1", TurnID: "turn_1"}, Capabilities: conversation.Capabilities{Answer: true}}
	f.setExecution(t, record.ID, execution)
	now := f.service.config.Clock()
	question := conversation.Question{ID: questionID, ConversationID: record.ID, Status: status, Owner: execution.Owner, Prompts: []conversation.Prompt{{ID: "color", Question: "Which color?", Options: []conversation.Option{{Label: "red"}, {Label: "blue"}}}}, CreatedAt: now, UpdatedAt: now}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		return writer.UpsertQuestion(t.Context(), conversationstore.Question{OrganizationID: f.project.OrganizationID, ConversationID: record.ID, Question: question})
	}); err != nil {
		t.Fatal(err)
	}
	return conversationQuestionFixture{conversationAPIFixture: f, conversationID: record.ID, questionID: questionID}

}

func (f conversationQuestionFixture) answer(t *testing.T, key, value string) *httptest.ResponseRecorder {
	t.Helper()
	return f.command(t, f.token, f.conversationID, conversation.Command{Key: key, Kind: conversation.CommandAnswer, QuestionID: f.questionID, Answers: map[string][]string{"color": {value}}})
}

func (f conversationQuestionFixture) questionStatus(t *testing.T) conversation.QuestionStatus {
	t.Helper()
	var status string
	if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT status FROM conversation_questions WHERE organization_id=$1 AND id=$2", f.project.OrganizationID, f.questionID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return conversation.QuestionStatus(status)
}

// TestConversationDuplicateAnswers covers the three ways one question can be
// answered twice: the same key retried, two keys racing, and a key arriving
// after the question already expired.
func TestConversationDuplicateAnswers(t *testing.T) {
	t.Parallel()

	t.Run("the same key returns the stored receipt", func(t *testing.T) {
		t.Parallel()
		f := newConversationQuestionFixture(t, conversation.QuestionPending)
		first := f.answer(t, "a1", "red")
		requireNativeStatus(t, first, http.StatusOK)
		replay := f.answer(t, "a1", "red")
		requireNativeStatus(t, replay, http.StatusOK)
		if replay.Body.String() != first.Body.String() {
			t.Fatalf("replay = %s, want %s", replay.Body.String(), first.Body.String())
		}
		var answers int
		if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND kind=$3", f.project.OrganizationID, f.conversationID, conversation.MessageAnswer).Scan(&answers); err != nil {
			t.Fatal(err)
		}
		if answers != 1 {
			t.Fatalf("answer messages = %d, want 1 (a replay must not append)", answers)
		}
	})

	for _, test := range []struct {
		name     string
		sameKey  bool
		accepted int
	}{
		{name: "two keys race and exactly one wins", accepted: 1},
		{name: "one key races and replays one receipt", sameKey: true, accepted: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newConversationQuestionFixture(t, conversation.QuestionPending)
			var wg sync.WaitGroup
			arrived, release := make(chan struct{}, 2), make(chan struct{})
			var calls atomic.Int64
			var releaseOnce sync.Once
			closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
			f.service.conversations.Store.Contents.(*conversationContentFixture).onIO = func() error {
				if calls.Add(1) <= 2 {
					arrived <- struct{}{}
					<-release
				}
				return nil
			}
			t.Cleanup(func() { closeRelease(); wg.Wait() })
			results := make([]*httptest.ResponseRecorder, 2)
			for index, value := range []string{"red", "blue"} {
				key := "race-" + strconv.Itoa(index)
				if test.sameKey {
					key, value = "race-shared", "red"
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[index] = f.answer(t, key, value)
				}()
			}
			for range 2 {
				select {
				case <-arrived:
				case <-testenv.WaitContext(t, t.Context()).Done():
					t.Fatal("both answers did not reach publication")
				}
			}
			closeRelease()
			wg.Wait()
			accepted, refused := 0, 0
			for _, response := range results {
				switch response.Code {
				case http.StatusOK:
					accepted++
					var receipt conversation.Receipt
					decodeHubResponse(t, response, &receipt)
					if receipt.Status != conversation.DeliveryQueued || receipt.QuestionID != f.questionID {
						t.Fatalf("winning receipt = %#v", receipt)
					}
				case http.StatusConflict:
					refused++
					if code := decodeNativeError(t, response).Code; code != "question_already_answered" {
						t.Fatalf("loser code = %q, want question_already_answered", code)
					}
				default:
					t.Fatalf("unexpected status %d: %s", response.Code, response.Body.String())
				}
			}
			if accepted != test.accepted || refused != 2-test.accepted {
				t.Fatalf("accepted %d refused %d, want %d and %d", accepted, refused, test.accepted, 2-test.accepted)
			}
			if test.sameKey && results[0].Body.String() != results[1].Body.String() {
				t.Fatal("concurrent replay changed the stored receipt")
			}
			var answers int
			if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND kind=$3", f.project.OrganizationID, f.conversationID, conversation.MessageAnswer).Scan(&answers); err != nil {
				t.Fatal(err)
			}
			if answers != 1 {
				t.Fatalf("answer messages = %d, want exactly one", answers)
			}
			if got := f.questionStatus(t); got != conversation.QuestionSending {
				t.Fatalf("question status = %q, want sending", got)
			}
		})
	}

	t.Run("an expired question is stale", func(t *testing.T) {
		t.Parallel()
		f := newConversationQuestionFixture(t, conversation.QuestionExpired)
		requireNativeError(t, f.answer(t, "late", "red"), http.StatusConflict, "stale_execution")
		if got := f.questionStatus(t); got != conversation.QuestionExpired {
			t.Fatalf("question status = %q, want expired", got)
		}
		var answers int
		if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND kind=$3", f.project.OrganizationID, f.conversationID, conversation.MessageAnswer).Scan(&answers); err != nil {
			t.Fatal(err)
		}
		if answers != 0 {
			t.Fatalf("answer messages = %d, want none", answers)
		}
	})
}

// conversationBurstDeltas appends one assistant message and count deltas to
// it, waking subscribers after each commit the way a worker batch does.
// It returns the sequence of event ids the burst produced.
func conversationBurstDeltas(t *testing.T, f streamFixture, id string, count int) []string {
	t.Helper()
	message := conversationstore.Message{OrganizationID: f.project.OrganizationID, ConversationID: id, ID: conversation.NewMessageID(), Role: conversation.RoleAssistant, Kind: conversation.MessageText, Delivery: conversation.DeliveryResponding, Actor: conversation.Actor{Kind: conversation.ActorRunner, PrincipalID: "runner"}, CreatedAt: f.service.config.Clock(), UpdatedAt: f.service.config.Clock()}
	ids := make([]string, 0, count+1)
	for index := range count + 1 {
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
			var err error
			if index == 0 {
				message, err = writer.CreateMessage(t.Context(), message)
				if err != nil {
					return err
				}
				err = appendPGConversationEvent(t.Context(), writer, f.project.OrganizationID, id, conversation.EventMessageAccepted, projectMessage(conversationMessageFromStore(message)), f.service.config.Clock())
			} else {
				text := "d" + strconv.Itoa(index-1)
				message.Text += text
				message, err = writer.UpdateMessage(t.Context(), message, message.Revision)
				if err != nil {
					return err
				}
				err = appendPGConversationEvent(t.Context(), writer, f.project.OrganizationID, id, conversation.EventMessageDelta, conversationDeltaBody(message.ID, int64(index-1), text), f.service.config.Clock())
			}
			if err != nil {
				return err
			}
			record, err := writer.Conversation(t.Context(), f.project.ID, id)
			if err == nil {
				ids = append(ids, strconv.FormatInt(record.EventSequence, 10))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.service.conversations.Broker.Notify(id)
	}
	return ids

}

// TestConversationTwoTabsShareOneOrderedLog covers two tabs on one
// conversation: both read the same ordered ids for a burst, and a tab that
// reconnects with a stale cursor receives exactly the gap, never a
// duplicate and never a hole.
func TestConversationTwoTabsShareOneOrderedLog(t *testing.T) {
	t.Parallel()
	f := newStreamFixture(t)
	id := f.create(t, f.token, map[string]any{"title": "Two tabs"}).Conversation.ID
	first := f.open(t, f.token, id, 0)
	second := f.open(t, f.token, id, 0)

	const deltas = 30
	want := conversationBurstDeltas(t, f, id, deltas)

	read := func(stream *sseStream, n int) []string {
		t.Helper()
		ids := make([]string, 0, n)
		for range n {
			ids = append(ids, stream.nextEvent(t).ID)
		}
		return ids
	}
	if got := read(first, len(want)); !conversationEqualIDs(got, want) {
		t.Fatalf("first tab ids = %v, want %v", got, want)
	}
	const reconnectAfter = 10
	if got := read(second, reconnectAfter); !conversationEqualIDs(got, want[:reconnectAfter]) {
		t.Fatalf("second tab ids = %v, want %v", got, want[:reconnectAfter])
	}
	second.close()

	cursor, err := strconv.ParseInt(want[reconnectAfter-1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	resumed := f.open(t, f.token, id, cursor)
	if got := read(resumed, len(want)-reconnectAfter); !conversationEqualIDs(got, want[reconnectAfter:]) {
		t.Fatalf("resumed ids = %v, want exactly the gap %v", got, want[reconnectAfter:])
	}
	resumed.close()
	first.close()
}

func conversationEqualIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestConversationRejectsReorderedWorkerReports covers turn events that
// arrive out of the order the ladder allows: a result for a control that was
// never handed out, and a completion for a turn that is not current. Both are
// rejected and neither may leave a trace.
func TestConversationRejectsReorderedWorkerReports(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)

	t.Run("a result before the hand-off is stale", func(t *testing.T) {
		queued := f.queue(t, conversation.MessageText, "early-1", "Not handed out yet", nil)
		if got := f.messages(t)[queued.ID]; got.Delivery != conversation.DeliveryQueued || got.AttemptID != "" {
			t.Fatalf("seeded control = %#v, want queued and unowned", got)
		}
		before := f.load(t)
		requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "control_result", "key": "early-1", "status": "delivered"}), http.StatusConflict, "stale_execution")
		after := f.load(t)
		if after.EventSeq != before.EventSeq || after.Revision != before.Revision {
			t.Fatalf("a rejected result changed state: seq %d->%d revision %d->%d", before.EventSeq, after.EventSeq, before.Revision, after.Revision)
		}
		requireConversationDelivery(t, f, queued, "early-1", conversation.DeliveryQueued)
	})

	t.Run("a completion for another turn is stale", func(t *testing.T) {
		requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"}), http.StatusAccepted)
		before := f.load(t)
		requireConversationErrorCode(t, f.turnEvents(t,
			map[string]any{"type": "delta", "provider_item_id": "item-1", "text": "would be lost"},
			map[string]any{"type": "turn_completed", "turn_id": "turn-other", "status": "completed"},
		), http.StatusConflict, "stale_execution")
		after := f.load(t)
		if after.EventSeq != before.EventSeq || after.Execution.Owner.TurnID != "turn-1" || after.Execution.Status != conversation.ExecutionRunning {
			t.Fatalf("state after a rejected batch = %#v seq %d, want unchanged from seq %d", after.Execution, after.EventSeq, before.EventSeq)
		}
		for _, message := range f.messages(t) {
			if message.ProviderItemID == "item-1" {
				t.Fatalf("a rolled-back batch left a message: %#v", message)
			}
		}
	})
}

// TestConversationQueueOverflowPersistsNothing covers the bounded control
// queue: the command that overflows it is rejected before anything is
// written, and the same key succeeds once the queue drains.
func TestConversationQueueOverflowPersistsNothing(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	f := newConversationAPIFixture(t, &ConversationConfig{Enabled: true, ControlQueueSize: 3, ArchiveContents: objects})
	record := f.create(t, f.token, map[string]any{"title": "Bounded"}).Conversation
	requireNativeStatus(t, f.link(t, f.token, record.ID, "link", true, "Bound the queue"), http.StatusOK)
	for _, key := range []string{"q1", "q2", "q3"} {
		response := f.command(t, f.token, record.ID, conversation.Command{Key: key, Kind: conversation.CommandMessage, Text: "Steer " + key})
		requireNativeStatus(t, response, http.StatusOK)
		var receipt conversation.Receipt
		decodeHubResponse(t, response, &receipt)
		if receipt.Status != conversation.DeliveryQueued {
			t.Fatalf("%s receipt = %#v", key, receipt)
		}
	}

	count := func(query string, args ...any) int {
		t.Helper()
		var total int
		if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), query, append([]any{f.project.OrganizationID}, args...)...).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return total
	}
	collaborationBytes := func() int64 {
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
	before := count("SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2", record.ID)
	beforePublications := objects.publications
	beforeBytes := collaborationBytes()
	overflow := conversation.Command{Key: "q4", Kind: conversation.CommandMessage, Text: "Too many"}
	requireNativeError(t, f.command(t, f.token, record.ID, overflow), http.StatusServiceUnavailable, "queue_full")
	if got := objects.publications; got != beforePublications {
		t.Fatalf("queue_full uploaded %d objects; want 0", got-beforePublications)
	}
	if got := collaborationBytes(); got != beforeBytes {
		t.Fatalf("queue_full changed collaboration_bytes from %d to %d", beforeBytes, got)
	}
	if got := count("SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2", record.ID); got != before {
		t.Fatalf("messages = %d, want %d (queue_full must not append)", got, before)
	}
	if got := count("SELECT count(*) FROM conversation_commands WHERE organization_id=$1 AND conversation_id=$2 AND key = 'q4'", record.ID); got != 0 {
		t.Fatal("queue_full must not reserve the key or store a receipt")
	}

	// Drain the queue the way a bound worker's poll does, then retry the key
	// that was rejected: it must be accepted as a first use, not replayed.
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		messages, err := w.FilteredMessages(t.Context(), conversationstore.MessageFilter{ConversationID: record.ID, Limit: 200, Oldest: true})
		if err != nil {
			return err
		}
		for _, message := range messages.Items {
			if message.Delivery == conversation.DeliveryQueued {
				message.Delivery = conversation.DeliverySent
				if _, err := w.UpdateMessage(t.Context(), message, message.Revision); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	response := f.command(t, f.token, record.ID, overflow)
	requireNativeStatus(t, response, http.StatusOK)
	var receipt conversation.Receipt
	decodeHubResponse(t, response, &receipt)
	if receipt.Status != conversation.DeliveryQueued || receipt.MessageID == "" {
		t.Fatalf("retry receipt = %#v", receipt)
	}
	if got := count("SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND command_key = 'q4'", record.ID); got != 1 {
		t.Fatalf("messages for the retried key = %d, want exactly 1", got)
	}
}

// TestConversationLostAcknowledgementStaysUnknown covers a control the
// worker reported as unknown: no later poll may quietly promote it to sent,
// and it is never handed out again.
func TestConversationLostAcknowledgementStaysUnknown(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"}), http.StatusAccepted)
	lost := f.queue(t, conversation.MessageText, "lost-1", "Did this arrive?", nil)

	response := f.controls(t, 0, 0)
	requireNativeStatus(t, response, http.StatusOK)
	var page workerControlsResponse
	decodeHubResponse(t, response, &page)
	if len(page.Controls) != 1 || page.Controls[0].MessageID != lost.ID {
		t.Fatalf("controls = %#v", page.Controls)
	}
	requireConversationDelivery(t, f, lost, "lost-1", conversation.DeliverySending)

	requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "control_result", "key": "lost-1", "status": "unknown", "error": "connection lost"}), http.StatusAccepted)
	requireConversationDelivery(t, f, lost, "lost-1", conversation.DeliveryUnknown)
	if failure := f.receipt(t, "lost-1").Error; failure == nil || failure.Code != "unknown" {
		t.Fatalf("receipt error = %#v, want the unknown reason", failure)
	}

	// The worker acknowledges the cursor it had already been handed. An
	// acknowledgement must never resurrect a control the worker itself
	// reported as unknown.
	acknowledged := f.controls(t, page.Cursor, 0)
	requireNativeStatus(t, acknowledged, http.StatusOK)
	var second workerControlsResponse
	decodeHubResponse(t, acknowledged, &second)
	if len(second.Controls) != 0 {
		t.Fatalf("controls after an unknown result = %#v, want none", second.Controls)
	}
	requireConversationDelivery(t, f, lost, "lost-1", conversation.DeliveryUnknown)

	// A poll from the start of the log must not re-deliver it either.
	replay := f.controls(t, 0, 0)
	requireNativeStatus(t, replay, http.StatusOK)
	var third workerControlsResponse
	decodeHubResponse(t, replay, &third)
	if len(third.Controls) != 0 {
		t.Fatalf("controls replayed from zero = %#v, want none", third.Controls)
	}
	requireConversationDelivery(t, f, lost, "lost-1", conversation.DeliveryUnknown)
	snapshot := (conversationAPIFixture{nativeFixture: f.nativeFixture}).snapshot(t, f.token, f.record.ID)
	if len(snapshot.Messages) != 1 {
		t.Fatalf("retained messages = %#v", snapshot.Messages)
	}
	retained := snapshot.Messages[0]
	if retained.ID != lost.ID || retained.Text != "Did this arrive?" || retained.Delivery != conversation.DeliveryUnknown || retained.AttemptID == nil || *retained.AttemptID != f.attempt || retained.TurnID == nil || *retained.TurnID != "turn-1" {
		t.Fatalf("unknown steering lost its content or owner: %#v", retained)
	}
}

func TestConversationSteerWithoutProviderTurnIdentity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		events []map[string]any
	}{
		{name: "running before turn identity", events: []map[string]any{{"type": "execution_status", "status": "running"}}},
		{name: "running after provider completion", events: []map[string]any{
			{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"},
			{"type": "turn_completed", "turn_id": "turn-1", "status": "completed"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newConversationWorkerFixture(t)
			requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
			requireNativeStatus(t, f.turnEvents(t, test.events...), http.StatusAccepted)
			record := f.load(t)
			if record.Execution.Status != conversation.ExecutionRunning || record.Execution.Owner.TurnID != "" || !record.Execution.Capabilities.Steer {
				t.Fatalf("execution without provider turn identity = %#v", record.Execution)
			}
			command := conversation.Command{Key: "late-1", Kind: conversation.CommandMessage, Text: "Use the attached evidence", Expected: conversation.Expected{AttemptID: f.attempt}}
			response := f.command(t, f.token, command)
			requireConversationErrorCode(t, response, http.StatusConflict, "stale_execution")
			if !strings.Contains(response.Body.String(), "after the next turn starts or this attempt finishes") {
				t.Fatalf("refusal lacks the next operator step: %s", response.Body.String())
			}
			after := f.load(t)
			if after.EventSeq != record.EventSeq || len(f.messages(t)) != 0 {
				t.Fatal("refused steering must not persist a message or change the conversation")
			}
			var reserved int
			if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_commands WHERE organization_id=$1 AND conversation_id=$2 AND key=$3", f.project.OrganizationID, f.record.ID, command.Key).Scan(&reserved); err != nil {
				t.Fatal(err)
			}
			if reserved != 0 {
				t.Fatal("refused steering must not reserve its idempotency key")
			}
			api := conversationAPIFixture{nativeFixture: f.nativeFixture}
			snapshot := api.snapshot(t, f.token, f.record.ID)
			execution := snapshot.Conversation.Execution
			if execution.Status != conversation.ExecutionRunning || execution.TurnID != nil || execution.Capabilities.Steer {
				t.Fatalf("steering advertised without provider turn identity: %#v", execution)
			}
			requireNativeStatus(t, f.unbind(t, "succeeded"), http.StatusOK)
			accepted := f.command(t, f.token, command)
			requireNativeStatus(t, accepted, http.StatusOK)
			var receipt conversation.Receipt
			decodeHubResponse(t, accepted, &receipt)
			if receipt.Status != conversation.DeliveryQueued {
				t.Fatalf("message after attempt completion = %#v", receipt)
			}
			f.release(t)
			f.claim(t)
			bound := f.bind(t, nil)
			requireNativeStatus(t, bound, http.StatusOK)
			var next workerBindResponse
			decodeHubResponse(t, bound, &next)
			if len(next.Pending) != 1 || next.Pending[0].MessageID != receipt.MessageID || next.Pending[0].Text != command.Text || next.Pending[0].Expected.AttemptID != f.attempt {
				t.Fatalf("next attempt pending controls = %#v", next.Pending)
			}
			requireNativeStatus(t, f.turnEvents(t,
				map[string]any{"type": "turn_started", "thread_id": "thread-2", "turn_id": "turn-2"},
				map[string]any{"type": "control_result", "key": command.Key, "status": "delivered"},
			), http.StatusAccepted)
			snapshot = api.snapshot(t, f.token, f.record.ID)
			if !snapshot.Conversation.Execution.Capabilities.Steer || len(snapshot.Messages) != 1 || snapshot.Messages[0].Delivery != conversation.DeliveryDelivered {
				t.Fatalf("delivery on the next provider turn = %#v", snapshot)
			}
			replayed := f.command(t, f.token, command)
			requireNativeStatus(t, replayed, http.StatusOK)
			var again conversation.Receipt
			decodeHubResponse(t, replayed, &again)
			if again.MessageID != receipt.MessageID || again.Status != conversation.DeliveryDelivered || len(f.messages(t)) != 1 {
				t.Fatalf("reconnected command duplicated or lost delivery: %#v", again)
			}
		})
	}

	for _, nextAttempt := range []bool{false, true} {
		t.Run("queued before completion/next_attempt="+strconv.FormatBool(nextAttempt), func(t *testing.T) {
			f := newConversationWorkerFixture(t)
			requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"}), http.StatusAccepted)
			command := conversation.Command{Key: "queued-1", Kind: conversation.CommandMessage, Text: "Use the attached evidence", Expected: conversation.Expected{AttemptID: f.attempt, TurnID: "turn-1"}}
			accepted := f.command(t, f.token, command)
			requireNativeStatus(t, accepted, http.StatusOK)
			var receipt conversation.Receipt
			decodeHubResponse(t, accepted, &receipt)
			queued := f.messages(t)[receipt.MessageID]
			requireConversationDelivery(t, f, queued, command.Key, conversation.DeliveryQueued)
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_completed", "turn_id": "turn-1", "status": "completed"}), http.StatusAccepted)
			if execution := f.load(t).Execution; execution.Status != conversation.ExecutionRunning || execution.Owner.TurnID != "" {
				t.Fatalf("execution after provider completion = %#v", execution)
			}
			for _, cursor := range []int64{0, queued.Seq} {
				response := f.controls(t, cursor, 0)
				requireNativeStatus(t, response, http.StatusOK)
				var page workerControlsResponse
				decodeHubResponse(t, response, &page)
				if len(page.Controls) != 0 || page.Cursor != cursor {
					t.Fatalf("controls between turns = %#v, want no handoff and unchanged cursor %d", page, cursor)
				}
			}
			requireConversationDelivery(t, f, queued, command.Key, conversation.DeliveryQueued)
			api := conversationAPIFixture{nativeFixture: f.nativeFixture}
			snapshot := api.snapshot(t, f.token, f.record.ID)
			if len(snapshot.Messages) != 1 || snapshot.Messages[0].ID != receipt.MessageID || snapshot.Messages[0].Text != command.Text || snapshot.Messages[0].Delivery != conversation.DeliveryQueued || snapshot.Messages[0].AttemptID == nil || *snapshot.Messages[0].AttemptID != f.attempt || snapshot.Messages[0].TurnID == nil || *snapshot.Messages[0].TurnID != "turn-1" {
				t.Fatalf("queued steering lost its content or owner: %#v", snapshot.Messages)
			}
			replayed := f.command(t, f.token, command)
			requireNativeStatus(t, replayed, http.StatusOK)
			var again conversation.Receipt
			decodeHubResponse(t, replayed, &again)
			if again.MessageID != receipt.MessageID || again.Status != conversation.DeliveryQueued || len(f.messages(t)) != 1 {
				t.Fatalf("reconnected command = %#v", again)
			}
			if nextAttempt {
				previous := f.generation()
				requireNativeStatus(t, f.unbind(t, "succeeded"), http.StatusOK)
				requireConversationDelivery(t, f, queued, command.Key, conversation.DeliveryQueued)
				f.release(t)
				f.claim(t)
				bound := f.bind(t, nil)
				requireNativeStatus(t, bound, http.StatusOK)
				var next workerBindResponse
				decodeHubResponse(t, bound, &next)
				if len(next.Pending) != 1 || next.Pending[0].MessageID != receipt.MessageID || next.Pending[0].Text != command.Text || next.Pending[0].Expected.AttemptID != f.attempt {
					t.Fatalf("next attempt pending controls = %#v", next.Pending)
				}
				f.as(previous, func() {
					requireConversationErrorCode(t, f.controls(t, 0, 0), http.StatusConflict, "stale_execution")
				})
			}
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-2", "turn_id": "turn-2"}), http.StatusAccepted)
			if !nextAttempt {
				response := f.controls(t, 0, 0)
				requireNativeStatus(t, response, http.StatusOK)
				var page workerControlsResponse
				decodeHubResponse(t, response, &page)
				if len(page.Controls) != 1 || page.Controls[0].MessageID != receipt.MessageID || page.Controls[0].Text != command.Text || page.Controls[0].Expected.AttemptID != f.attempt || page.Controls[0].Expected.TurnID != "turn-2" {
					t.Fatalf("next turn controls = %#v", page.Controls)
				}
				requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "control_result", "key": command.Key, "status": "delivered"}), http.StatusAccepted)
			}
			requireConversationDelivery(t, f, queued, command.Key, conversation.DeliveryDelivered)
			response := f.controls(t, 0, 0)
			requireNativeStatus(t, response, http.StatusOK)
			var page workerControlsResponse
			decodeHubResponse(t, response, &page)
			if len(page.Controls) != 0 {
				t.Fatalf("delivered steering replayed: %#v", page.Controls)
			}
		})
	}
}

func TestConversationHubRestartRecovery(t *testing.T) {
	t.Parallel()
	t.Run("restart reconciles owners", func(t *testing.T) {
		t.Parallel()
		for _, test := range []struct {
			name         string
			query        string
			retainsOwner bool
		}{
			{name: "removed policy preserves owner", query: "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", retainsOwner: true},
			{name: "released lease", query: "UPDATE leases SET released_at=acquired_at WHERE organization_id=$1 AND lease_id=$2"},
			{name: "terminal attempt", query: "UPDATE native_attempts SET status='succeeded' WHERE organization_id=$1 AND lease_id=$2"},
			{name: "foreign attempt"},
			{name: "foreign work item"},
			{name: "foreign run"},
			{name: "wrong fence"},
		} {
			t.Run(test.name, func(t *testing.T) {
				t.Parallel()
				f := newConversationWorkerFixture(t)
				requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
				requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"}), http.StatusAccepted)
				original := f.load(t).Execution
				wantStatus, wantCapabilities := conversation.ExecutionInterrupted, conversation.Capabilities{}
				if test.retainsOwner {
					wantStatus, wantCapabilities = conversation.ExecutionRunning, original.Capabilities
				}
				if test.query != "" {
					target := any(f.lease.ID)
					if test.retainsOwner {
						target = f.project.ID
					}
					if _, err := conversationTestAdmin(t, f.service).ExecContext(t.Context(), test.query, f.project.OrganizationID, target); err != nil {
						t.Fatal(err)
					}
				} else {
					foreignItem := tracker.NativeWorkItemID("")
					if test.name == "foreign work item" {
						foreignItem = f.create(t, "foreign-worker-issue").WorkItemID
					}
					f.writeTenant(t, func(w tenantstore.Writer) error {
						row, err := w.Conversation(t.Context(), f.project.ID, f.record.ID)
						if err != nil {
							return err
						}
						switch test.name {
						case "foreign attempt":
							row.Execution.Owner.AttemptID = "foreign-attempt"
						case "foreign work item":
							row.WorkItemID = string(foreignItem)
						case "foreign run":
							row.Execution.Owner.RunID = "foreign-run"
						case "wrong fence":
							row.Execution.Owner.FencingToken++
						default:
							return fmt.Errorf("unknown owner mismatch %q", test.name)
						}
						_, err = w.UpdateConversation(t.Context(), row, row.Revision)
						return err
					})
				}
				if err := f.chat.ReconcileExecutions(t.Context()); err != nil {
					t.Fatal(err)
				}
				if execution := f.load(t).Execution; execution.Status != wantStatus {
					t.Fatalf("reconciled execution = %#v, want status %s", execution, wantStatus)
				}
				f.restart(t)
				if execution := f.load(t).Execution; execution.Status != wantStatus || execution.Capabilities != wantCapabilities {
					t.Fatalf("restarted execution = %#v, want status %s and capabilities %#v", execution, wantStatus, wantCapabilities)
				}
				if test.retainsOwner {
					if execution := f.load(t).Execution; execution.Owner != original.Owner {
						t.Fatalf("restart changed execution owner: %#v", execution)
					}
					requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)
					requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "continued", "text": "continued evidence"}), http.StatusAccepted)
					return
				}
				requireConversationErrorCode(t, f.controls(t, 0, 0), http.StatusConflict, "stale_execution")
				requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "late", "text": "late evidence"}), http.StatusConflict, "stale_execution")
			})
		}
	})

	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t,
		map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"},
		map[string]any{"type": "delta", "provider_item_id": "item-1", "text": "partial"},
		map[string]any{"type": "question_opened", "request_id": "req-1", "thread_id": "thread-1", "turn_id": "turn-1", "prompts": []map[string]any{{"id": "q", "question": "Continue?"}}},
	), http.StatusAccepted)
	handed := f.queue(t, conversation.MessageText, "restart-handed", "Handed out", nil)
	requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)
	waiting := f.queue(t, conversation.MessageText, "restart-waiting", "Still waiting", nil)
	requireConversationDelivery(t, f, handed, "restart-handed", conversation.DeliverySending)
	requireConversationDelivery(t, f, waiting, "restart-waiting", conversation.DeliveryQueued)
	before := f.messages(t)
	execution := f.load(t).Execution

	f.restart(t)

	record := f.load(t)
	if record.Execution.Status != execution.Status || record.Execution.Owner != execution.Owner || record.Execution.Capabilities != execution.Capabilities {
		t.Fatalf("execution after restart = %#v, want current worker %#v", record.Execution, execution)
	}
	if record.Execution.Owner.AttemptID != f.attempt {
		t.Fatalf("the owner tuple must survive a restart: %#v", record.Execution.Owner)
	}
	requireConversationDelivery(t, f, handed, "restart-handed", conversation.DeliverySending)
	requireConversationDelivery(t, f, waiting, "restart-waiting", conversation.DeliveryQueued)
	if got := f.questions(t)[0].Status; got != conversation.QuestionPending {
		t.Fatalf("question status = %q, want pending", got)
	}
	after := f.messages(t)
	if len(after) != len(before) {
		t.Fatalf("messages = %d, want %d (a restart must not duplicate history)", len(after), len(before))
	}
	for _, message := range after {
		if message.Role == conversation.RoleAssistant && message.ProviderItemID == "item-1" {
			if message.Delivery != conversation.DeliveryResponding || message.Text != "partial" {
				t.Fatalf("streaming assistant message after restart = %#v", message)
			}
		}
	}

	t.Run("a replayed command key returns the stored receipt", func(t *testing.T) {
		f.writeTenant(t, func(w tenantstore.Writer) error {
			now := f.service.config.Clock()
			stored, inserted, err := w.ReserveCommand(t.Context(), conversationstore.Command{OrganizationID: f.project.OrganizationID, ConversationID: f.record.ID, Key: "restart-handed", Kind: conversation.CommandMessage, RequestHash: "hash-restart-handed", Receipt: conversation.Receipt{Key: "restart-handed", Kind: conversation.CommandMessage, Status: conversation.DeliverySaved, UpdatedAt: now}, CreatedAt: now, UpdatedAt: now})
			if err != nil || inserted {
				t.Fatalf("ReserveCommand() = %#v, inserted=%v, %v", stored, inserted, err)
			}
			if stored.Receipt.Status != conversation.DeliverySending || stored.Receipt.MessageID != handed.ID {
				t.Fatalf("stored receipt = %#v", stored.Receipt)
			}
			return nil
		})
	})

	t.Run("pending work is woken again", func(t *testing.T) {
		router := f.chat.Controls
		recorder := &recordingWaker{}
		f.chat.Controls = recorder
		defer func() { f.chat.Controls = router }()
		if err := f.chat.WakePending(t.Context()); err != nil {
			t.Fatalf("wakePending() error = %v", err)
		}
		if len(recorder.woken) != 1 || recorder.woken[0] != f.record.ID {
			t.Fatalf("woken = %v, want [%s]", recorder.woken, f.record.ID)
		}
	})

	t.Run("the original worker resumes controls and evidence", func(t *testing.T) {
		response := f.controls(t, handed.Seq, 0)
		requireNativeStatus(t, response, http.StatusOK)
		var page workerControlsResponse
		decodeHubResponse(t, response, &page)
		if len(page.Controls) != 1 || page.Controls[0].MessageID != waiting.ID || page.Controls[0].Expected.AttemptID != f.attempt || page.Controls[0].Expected.TurnID != "turn-1" {
			t.Fatalf("controls after reconnect = %#v", page.Controls)
		}
		requireConversationDelivery(t, f, handed, "restart-handed", conversation.DeliverySent)
		requireNativeStatus(t, f.turnEvents(t,
			map[string]any{"type": "control_result", "key": "restart-handed", "status": "delivered"},
			map[string]any{"type": "control_result", "key": "restart-waiting", "status": "delivered"},
			map[string]any{"type": "delta", "provider_item_id": "item-1", "text": " resumed"},
		), http.StatusAccepted)
		requireConversationDelivery(t, f, handed, "restart-handed", conversation.DeliveryDelivered)
		requireConversationDelivery(t, f, waiting, "restart-waiting", conversation.DeliveryDelivered)
		for _, message := range f.messages(t) {
			if message.ProviderItemID == "item-1" && message.Text != "partial resumed" {
				t.Fatalf("resumed evidence = %#v", message)
			}
		}
		requireConversationErrorCode(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "foreign-turn"}), http.StatusConflict, "stale_execution")
		requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_completed", "turn_id": "turn-1", "status": "completed"}), http.StatusAccepted)
		requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-2"}), http.StatusAccepted)
		if owner := f.load(t).Execution.Owner; owner.TurnID != "turn-2" || owner.AttemptID != execution.Owner.AttemptID {
			t.Fatalf("next provider turn = %#v", owner)
		}
		requireNativeStatus(t, f.unbind(t, "succeeded"), http.StatusOK)
		requireConversationErrorCode(t, f.controls(t, page.Cursor, 0), http.StatusConflict, "stale_execution")
	})
}

// TestConversationWorkerRestartDeliversQueuedControlOnce covers a runner
// restart: the replacement attempt receives the message that is still
// queued exactly once, and never the answer the interrupted attempt was
// already sending.
func TestConversationWorkerRestartDeliversQueuedControlOnce(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t,
		map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"},
		map[string]any{"type": "question_opened", "request_id": "req-1", "thread_id": "thread-1", "turn_id": "turn-1", "prompts": []map[string]any{{"id": "q", "question": "Continue?"}}},
	), http.StatusAccepted)
	question := f.questions(t)[0]
	handed := f.queue(t, conversation.MessageText, "text-1", "Later", nil)
	answer := f.queue(t, conversation.MessageAnswer, "answer-1", "", map[string]any{"question_id": question.ID, "answers": map[string][]string{"q": {"yes"}}})
	requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)
	// Accepted after the hand-off, so this one was never given to a worker.
	text := f.queue(t, conversation.MessageText, "text-2", "And this one too", nil)
	requireNativeStatus(t, f.unbind(t, "interrupted"), http.StatusOK)
	requireConversationDelivery(t, f, handed, "text-1", conversation.DeliveryUnknown)
	requireConversationDelivery(t, f, text, "text-2", conversation.DeliveryQueued)
	requireConversationDelivery(t, f, answer, "answer-1", conversation.DeliveryUnknown)
	before := len(f.messages(t))

	f.release(t)
	f.runner = conversationWorkerRunner(t, f.nativeFixture)
	f.worker = f.runner.redemption.Credential
	f.claim(t)
	response := f.bind(t, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var bound workerBindResponse
	decodeHubResponse(t, response, &bound)
	if len(bound.Pending) != 1 || bound.Pending[0].MessageID != text.ID || bound.Pending[0].Kind != "message" {
		t.Fatalf("pending = %#v, want only the queued message %s", bound.Pending, text.ID)
	}
	if bound.Pending[0].Expected.AttemptID != f.attempt {
		t.Fatalf("expected attempt = %q, want %q", bound.Pending[0].Expected.AttemptID, f.attempt)
	}
	requireConversationDelivery(t, f, answer, "answer-1", conversation.DeliveryUnknown)

	acknowledged := f.controls(t, bound.Cursor, 0)
	requireNativeStatus(t, acknowledged, http.StatusOK)
	var page workerControlsResponse
	decodeHubResponse(t, acknowledged, &page)
	if len(page.Controls) != 0 {
		t.Fatalf("controls after the acknowledgement = %#v, want none", page.Controls)
	}
	requireConversationDelivery(t, f, text, "text-2", conversation.DeliverySent)
	requireConversationDelivery(t, f, answer, "answer-1", conversation.DeliveryUnknown)
	requireConversationDelivery(t, f, handed, "text-1", conversation.DeliveryUnknown)
	// The replacement runner was handed a transcript, which the history
	// records; nothing else was appended and no control was duplicated.
	if got := len(f.messages(t)); got != before+1 {
		t.Fatalf("messages = %d, want %d and the transcript notice", got, before+1)
	}
	requireConversationTranscriptNotice(t, f)
}

// requireConversationTranscriptNotice asserts the conversation carries
// exactly one transcript hand-off notice with the contract's copy and that
// the count it names matches the transcript that was actually handed over.
func requireConversationTranscriptNotice(t *testing.T, f *conversationWorkerFixture) {
	t.Helper()
	notices := make([]conversationMessageRecord, 0, 1)
	for _, message := range f.messages(t) {
		if message.Role == conversation.RoleSystem && message.Kind == conversation.MessageStatus && strings.HasPrefix(message.Text, "Provider history was not available") {
			notices = append(notices, message)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("transcript notices = %d, want exactly one", len(notices))
	}
	if !strings.HasSuffix(notices[0].Text, " messages") || !strings.Contains(notices[0].Text, "continuing from a transcript of the last ") {
		t.Fatalf("notice = %q, want the contract copy", notices[0].Text)
	}
	if notices[0].Delivery != conversation.DeliverySaved {
		t.Fatalf("notice delivery = %q, want saved", notices[0].Delivery)
	}
}

// TestConversationRetryReQueuesOneMessage covers the explicit retry that
// replaces automatic replay: a control the hub could not establish goes back
// on the ladder under its own message id, the next attempt receives it
// exactly once, a delivered message cannot be retried, and a replayed retry
// key answers with the stored receipt.
func TestConversationRetryReQueuesOneMessage(t *testing.T) {
	t.Parallel()
	f := newConversationWorkerFixture(t)
	requireNativeStatus(t, f.bind(t, nil), http.StatusOK)
	requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-1", "turn_id": "turn-1"}), http.StatusAccepted)
	lost := f.queue(t, conversation.MessageText, "lost-1", "Did this arrive?", nil)
	requireNativeStatus(t, f.controls(t, 0, 0), http.StatusOK)
	requireNativeStatus(t, f.unbind(t, "interrupted"), http.StatusOK)
	requireConversationDelivery(t, f, lost, "lost-1", conversation.DeliveryUnknown)
	before := len(f.messages(t))
	var dispatchBefore tenantstore.DispatchState
	f.readTenant(t, func(reader tenantstore.Reader) error {
		var err error
		dispatchBefore, err = reader.(tenantstore.DispatchReader).IssueDispatchState(t.Context(), f.project.ID, f.issue.WorkItemID)
		return err
	})

	retry := conversation.Command{Key: "retry-1", Kind: conversation.CommandRetry, MessageID: lost.ID}
	operator, principal := conversationOperatorToken(t, f.nativeFixture, "retry-operator")
	response := f.command(t, operator, retry)
	requireNativeStatus(t, response, http.StatusOK)
	var receipt conversation.Receipt
	decodeHubResponse(t, response, &receipt)
	if receipt.Status != conversation.DeliveryQueued || receipt.MessageID != lost.ID || receipt.Kind != conversation.CommandRetry {
		t.Fatalf("retry receipt = %#v, want queued for %s", receipt, lost.ID)
	}
	assertQueuedDispatch := func() {
		t.Helper()
		f.readTenant(t, func(reader tenantstore.Reader) error {
			state, err := reader.(tenantstore.DispatchReader).IssueDispatchState(t.Context(), f.project.ID, f.issue.WorkItemID)
			if err != nil {
				return err
			}
			if state.Generation != dispatchBefore.Generation+1 || state.RequestedAt == nil {
				t.Fatalf("queued retry dispatch = %+v, previous generation=%d", state, dispatchBefore.Generation)
			}
			lease, err := reader.Lease(t.Context(), string(f.lease.ID))
			if err == nil && (lease.ReleasedAt != nil || lease.FencingToken != int64(f.lease.FencingToken)) {
				t.Fatalf("retry changed the live lease: %+v", lease)
			}
			return err
		})
	}
	assertQueuedDispatch()
	stored := f.messages(t)[lost.ID]
	if stored.Delivery != conversation.DeliveryQueued || stored.AttemptID != "" || stored.TurnID != "" {
		t.Fatalf("retried message = %#v, want queued and unowned", stored)
	}
	if stored.UpdatedAt.Before(lost.UpdatedAt) {
		t.Fatalf("updated_at = %s, want at least %s", stored.UpdatedAt, lost.UpdatedAt)
	}
	if !conversationEmittedMessageUpdate(t, f, lost.ID) {
		t.Fatal("a retry must emit message.updated so every tab sees the new delivery")
	}
	if got := len(f.messages(t)); got != before {
		t.Fatalf("messages = %d, want %d (a retry must not duplicate the message)", got, before)
	}

	t.Run("the retry key replays its own receipt", func(t *testing.T) {
		replay := f.command(t, operator, retry)
		requireNativeStatus(t, replay, http.StatusOK)
		var again conversation.Receipt
		decodeHubResponse(t, replay, &again)
		if again.Key != receipt.Key || again.Status != receipt.Status || again.MessageID != receipt.MessageID {
			t.Fatalf("replayed receipt = %#v, want %#v", again, receipt)
		}
		assertQueuedDispatch()
	})
	t.Run("a revoked actor cannot change the queued intent", func(t *testing.T) {
		conversationRevokeToken(t, f.service, principal)
		requireConversationErrorCode(t, f.command(t, operator, retry), http.StatusUnauthorized, "unauthorized")
		denied := retry
		denied.Key = "retry-revoked"
		requireConversationErrorCode(t, f.command(t, operator, denied), http.StatusUnauthorized, "unauthorized")
		assertQueuedDispatch()
		f.readTenant(t, func(reader tenantstore.Reader) error {
			_, found, err := reader.Command(t.Context(), f.record.ID, denied.Key)
			if found {
				t.Fatal("revoked actor reserved a new command")
			}
			return err
		})
	})

	t.Run("the next attempt is handed the message once", func(t *testing.T) {
		f.release(t)
		f.claim(t)
		response := f.bind(t, nil)
		requireNativeStatus(t, response, http.StatusOK)
		var bound workerBindResponse
		decodeHubResponse(t, response, &bound)
		if len(bound.Pending) != 1 || bound.Pending[0].MessageID != lost.ID {
			t.Fatalf("pending = %#v, want only the retried %s", bound.Pending, lost.ID)
		}
		acknowledged := f.controls(t, bound.Cursor, 0)
		requireNativeStatus(t, acknowledged, http.StatusOK)
		var page workerControlsResponse
		decodeHubResponse(t, acknowledged, &page)
		if len(page.Controls) != 0 {
			t.Fatalf("controls after the acknowledgement = %#v, want none", page.Controls)
		}
		if got := f.messages(t)[lost.ID].Delivery; got != conversation.DeliverySent {
			t.Fatalf("delivery after the hand-off = %q, want sent", got)
		}
	})

	t.Run("a message that is not retryable is refused", func(t *testing.T) {
		requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "turn_started", "thread_id": "thread-2", "turn_id": "turn-2"}), http.StatusAccepted)
		if got := f.messages(t)[lost.ID].Delivery; got != conversation.DeliveryDelivered {
			t.Fatalf("delivery after the turn started = %q, want delivered", got)
		}
		failure := requireNativeError(t, f.command(t, f.token, conversation.Command{Key: "retry-2", Kind: conversation.CommandRetry, MessageID: lost.ID}), http.StatusUnprocessableEntity, "invalid_request")
		if !strings.Contains(failure.Message, "delivered") {
			t.Fatalf("message = %q, want it to name the delivery", failure.Message)
		}
	})

	t.Run("a message from another conversation is refused", func(t *testing.T) {
		requireNativeError(t, f.command(t, f.token, conversation.Command{Key: "retry-3", Kind: conversation.CommandRetry, MessageID: conversation.NewMessageID()}), http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("an assistant message is refused", func(t *testing.T) {
		var assistant string
		for id, message := range f.messages(t) {
			if message.Role == conversation.RoleAssistant {
				assistant = id
			}
		}
		if assistant == "" {
			requireNativeStatus(t, f.turnEvents(t, map[string]any{"type": "delta", "provider_item_id": "item-1", "text": "hello"}), http.StatusAccepted)
			for id, message := range f.messages(t) {
				if message.Role == conversation.RoleAssistant {
					assistant = id
				}
			}
		}
		requireNativeError(t, f.command(t, f.token, conversation.Command{Key: "retry-4", Kind: conversation.CommandRetry, MessageID: assistant}), http.StatusUnprocessableEntity, "invalid_request")
	})
}

// conversationEmittedMessageUpdate reports whether the conversation's event
// log carries a message.updated frame naming the message.
func conversationEmittedMessageUpdate(t *testing.T, f *conversationWorkerFixture, messageID string) bool {
	t.Helper()
	found := false
	f.readTenant(t, func(reader tenantstore.Reader) error {
		var after int64
		for {
			page, err := reader.ConversationEvents(t.Context(), f.record.ID, after, corestore.MaxPageSize)
			if err != nil {
				return err
			}
			for _, event := range page.Items {
				if event.Type != conversation.EventMessageUpdated {
					continue
				}
				var message struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(event.Data, &message); err != nil {
					return err
				}
				if message.ID == messageID {
					found = true
					return nil
				}
			}
			if page.Next == 0 {
				return nil
			}
			after = page.Next
		}
	})
	return found
}
