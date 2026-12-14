package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/conversation"
)

type testAttachment struct {
	ID      string
	Name    string
	MIME    string
	Size    int64
	Content []byte
}

func formatTestAttachments(attachments []testAttachment) string {
	var b strings.Builder
	for _, attachment := range attachments {
		if strings.HasPrefix(attachment.MIME, "image/") || len(attachment.Content) == 0 {
			continue
		}
		b.WriteString(string(attachment.Content))
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return ""
	}
	return "<attachments>\n" + b.String() + "</attachments>"
}

type fakeLiveBackend struct {
	live bool
}

func (b fakeLiveBackend) SupportsLiveControl() bool { return b.live }

type fakeBindExecution struct {
	session      *fakeConversationSession
	bindErr      error
	capabilities ConversationCapabilities
	resumeThread string
}

func (e *fakeBindExecution) BindConversation(_ context.Context, capabilities ConversationCapabilities, resumeThreadID string) (ConversationSession[testAttachment], error) {
	e.capabilities = capabilities
	e.resumeThread = resumeThreadID
	if e.bindErr != nil {
		return nil, e.bindErr
	}
	return e.session, nil
}

type fakeConversationSession struct {
	continuation       bool
	pendingAttachments []testAttachment
	mu                 sync.Mutex
	commands           chan AgentControl[testAttachment]
	pending            string
	pendingKeys        []string
	resume             string
	preferences        ConversationPreferences
	thread             string
	turn               string
	events             []ConversationTurnEvent
	lastStatus         string
	resumeMode         string
	controls           int
	finished           int
	closed             bool
	outcome            string
	closeErr           error
}

func newFakeConversationSession() *fakeConversationSession {
	return &fakeConversationSession{commands: make(chan AgentControl[testAttachment], 4)}
}

func (s *fakeConversationSession) Continuation() bool { return s.continuation }

func (*fakeConversationSession) ConversationID() string              { return "conv_1" }
func (s *fakeConversationSession) ResumeThreadID() string            { return s.resume }
func (s *fakeConversationSession) PendingPrompt() (string, []string) { return s.pending, s.pendingKeys }

func (s *fakeConversationSession) PendingAttachments() []testAttachment { return s.pendingAttachments }

func (s *fakeConversationSession) Preferences() ConversationPreferences { return s.preferences }

func (s *fakeConversationSession) ResumeMode() string { return s.resumeMode }

func (s *fakeConversationSession) LastTurnStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastStatus
}

func (s *fakeConversationSession) Control(turn ConversationTurnHooks) *AgentConversationControl[testAttachment] {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.controls++
	return &AgentConversationControl[testAttachment]{Commands: s.commands, InputRequested: turn.InputRequested, QuestionTimeout: turn.QuestionTimeout}
}

func (s *fakeConversationSession) FinishTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished++
}

func (s *fakeConversationSession) Report(_ context.Context, events []ConversationTurnEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("session closed")
	}
	for _, event := range events {
		switch event.Type {
		case ConversationEventTurnStarted:
			s.thread, s.turn = event.ThreadID, event.TurnID
		case ConversationEventTurnCompleted:
			s.lastStatus = event.Status
		}
	}
	s.events = append(s.events, events...)
	return nil
}

func (s *fakeConversationSession) Close(_ context.Context, outcome string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.outcome = outcome
	s.closeErr = err
	return nil
}

var errTestOperatorStopped = errors.New("operator stopped")

func isTestCooperativeStop(err error) bool {
	return errors.Is(err, errTestOperatorStopped)
}

func TestConversationOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		ended      bool
		completed  bool
		err        error
		lastStatus string
		want       string
	}{
		{name: "completed", completed: true, want: ConversationOutcomeSucceeded},
		{name: "failed state", completed: false, want: ConversationOutcomeFailed},
		{name: "error", completed: true, err: errors.New("boom"), want: ConversationOutcomeFailed},
		{name: "operator stop", err: errTestOperatorStopped, want: ConversationOutcomeCancelled},
		{name: "context ended", ended: true, completed: true, want: ConversationOutcomeInterrupted},
		{name: "reported completed", completed: true, lastStatus: ConversationTurnCompleted, want: ConversationOutcomeSucceeded},
		{name: "reported interrupted", completed: true, lastStatus: ConversationTurnInterrupted, want: ConversationOutcomeInterrupted},
		{name: "reported failed", completed: true, lastStatus: ConversationTurnFailed, want: ConversationOutcomeFailed},
		{name: "reported status is mixed case", completed: true, lastStatus: " Interrupted ", want: ConversationOutcomeInterrupted},
		{name: "reported status never overrides a stop", err: errTestOperatorStopped, lastStatus: ConversationTurnFailed, want: ConversationOutcomeCancelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			if test.ended {
				ended, cancel := context.WithCancel(ctx)
				cancel()
				ctx = ended
			}
			if got := Outcome(ctx, test.completed, test.err, test.lastStatus, isTestCooperativeStop); got != test.want {
				t.Fatalf("outcome = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConversationTurnStatus(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		ended bool
		err   error
		want  string
	}{
		{name: "completed", want: ConversationTurnCompleted},
		{name: "failed", err: errors.New("boom"), want: ConversationTurnFailed},
		{name: "cancelled", ended: true, err: context.Canceled, want: ConversationTurnInterrupted},
		{name: "operator stop", err: errTestOperatorStopped, want: ConversationTurnInterrupted},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			if test.ended {
				ended, cancel := context.WithCancel(ctx)
				cancel()
				ctx = ended
			}
			if got := TurnStatus(ctx, test.err, isTestCooperativeStop); got != test.want {
				t.Fatalf("status = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConversationAnswersUseTheProviderPromptIDs(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", conversation.MaxPromptIDBytes+1)
	tests := []struct {
		name      string
		questions string
		answer    func(prompts []conversation.Prompt) map[string][]string
		want      map[string][]string
	}{
		{
			name:      "a generated id answers under the provider id",
			questions: `[{"id":"` + long + `","question":"Long?"},{"id":"short","question":"Short?"}]`,
			answer: func(prompts []conversation.Prompt) map[string][]string {
				return map[string][]string{prompts[0].ID: {"yes"}, prompts[1].ID: {"no"}}
			},
			want: map[string][]string{long: {"yes"}, "short": {"no"}},
		},
		{
			name:      "a missing or blank id answers under the provider's own id",
			questions: `[{"question":"None?"},{"id":"  ","question":"Blank?"}]`,
			answer: func(prompts []conversation.Prompt) map[string][]string {
				return map[string][]string{prompts[0].ID: {"a"}, prompts[1].ID: {"b"}}
			},
			want: map[string][]string{"": {"a"}, "  ": {"b"}},
		},
		{
			name:      "provider ids within the limits pass through",
			questions: `[{"id":"short","question":"Short?"}]`,
			answer: func(prompts []conversation.Prompt) map[string][]string {
				return map[string][]string{prompts[0].ID: {"no"}}
			},
			want: map[string][]string{"short": {"no"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			session := newFakeConversationSession()
			run := &Run[testAttachment]{session: session, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			control := run.PrepareTurn(TurnRequest[testAttachment]{}).ConversationControl
			if control == nil || control.TranslateAnswers == nil {
				t.Fatal("the turn control has no answer translation")
			}
			if err := control.InputRequested(AgentInputRequest{ID: "req-1", ThreadID: "thread-1", TurnID: "turn-1", Questions: json.RawMessage(test.questions)}); err != nil {
				t.Fatal(err)
			}
			var prompts []conversation.Prompt
			for _, event := range session.events {
				if event.Type == ConversationEventQuestionOpened {
					if err := json.Unmarshal(event.Prompts, &prompts); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := conversation.ValidatePrompts(prompts); err != nil {
				t.Fatalf("hub validation = %v", err)
			}
			got := control.TranslateAnswers("req-1", test.answer(prompts))
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("translated answers = %v, want %v", got, test.want)
			}
			if other := control.TranslateAnswers("req-2", map[string][]string{prompts[0].ID: {"x"}}); len(other[prompts[0].ID]) != 1 {
				t.Fatalf("another request's answers were translated: %v", other)
			}
		})
	}
}

func TestConversationItemSummary(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 3000)
	for _, test := range []struct {
		name   string
		update Update
		want   string
		maxLen int
	}{
		{"started", Update{Type: UpdateToolStarted, Tool: "shell", Command: "go build ./..."}, "shell: go build ./...", 0},
		{"completed", Update{Type: UpdateToolCompleted, Tool: "shell", Command: "go build ./...", Status: "failed"}, "shell failed: go build ./...", 0},
		{"bounded", Update{Type: UpdateToolStarted, Tool: "shell", Command: long}, "", conversationSummaryLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := ItemSummary(test.update)
			if test.maxLen > 0 {
				if len(got) > test.maxLen {
					t.Fatalf("summary length %d exceeds %d", len(got), test.maxLen)
				}
				return
			}
			if got != test.want {
				t.Fatalf("summary = %q, want %q", got, test.want)
			}
		})
	}
}

// A turn started from queued messages carries their files: images as
// provider image input and text files as one delimited data block after the
// prompt.
func TestConversationRunPrepareTurnCarriesPendingAttachments(t *testing.T) {
	t.Parallel()
	image := testAttachment{ID: "att_1", Name: "shot.png", MIME: "image/png", Size: 3, Content: []byte("png")}
	notes := testAttachment{ID: "att_2", Name: "notes.md", MIME: "text/markdown", Size: 9, Content: []byte("lease log")}
	cases := []struct {
		name        string
		pending     string
		attachments []testAttachment
		delivered   bool
		wantCount   int
		wantInBlock bool
	}{
		{name: "no attachments", pending: "Fix the lease"},
		{name: "an image is provider input only", pending: "Look", attachments: []testAttachment{image}, wantCount: 1},
		{name: "a text file is also a data block", pending: "Read", attachments: []testAttachment{notes}, wantCount: 1, wantInBlock: true},
		{name: "both", pending: "Both", attachments: []testAttachment{image, notes}, wantCount: 2, wantInBlock: true},
		{name: "already delivered carries nothing again", pending: "Again", attachments: []testAttachment{image, notes}, delivered: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			session := newFakeConversationSession()
			session.pending = test.pending
			session.pendingAttachments = test.attachments
			run := &Run[testAttachment]{session: session, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), formatAttachments: formatTestAttachments, pendingDelivered: test.delivered}
			request := run.PrepareTurn(TurnRequest[testAttachment]{Prompt: "Do the work"})
			if len(request.Attachments) != test.wantCount {
				t.Fatalf("turn attachments = %+v, want %d", request.Attachments, test.wantCount)
			}
			if !strings.Contains(request.Prompt, "Do the work") {
				t.Fatalf("prompt lost the workflow instructions: %q", request.Prompt)
			}
			if got := strings.Contains(request.Prompt, "lease log"); got != test.wantInBlock {
				t.Fatalf("prompt carries the text file = %t, want %t: %q", got, test.wantInBlock, request.Prompt)
			}
			if strings.Contains(request.Prompt, "png") && !test.wantInBlock {
				t.Fatalf("an image must never be inlined as text: %q", request.Prompt)
			}
			if test.wantCount > 0 && strings.Index(request.Prompt, "Do the work") > strings.Index(request.Prompt, "<attachments>") && test.wantInBlock {
				t.Fatalf("the data block must follow the instructions: %q", request.Prompt)
			}
		})
	}
}

func TestBindConversationNamesTheRunsResumeThread(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		thread string
	}{
		{name: "fresh run", thread: ""},
		{name: "run resuming its own provider thread", thread: "thread-local"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			execution := &fakeBindExecution{session: newFakeConversationSession()}
			run, err := Bind(t.Context(), BindParams[testAttachment]{
				Execution:      execution,
				Backend:        fakeLiveBackend{live: true},
				ResumeThreadID: test.thread,
				Issue:          connector.Issue{ID: "native"},
				Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil || run == nil {
				t.Fatal("bind returned no conversation")
			}
			if execution.resumeThread != test.thread {
				t.Fatalf("bind resume thread = %q, want %q", execution.resumeThread, test.thread)
			}
		})
	}
}
