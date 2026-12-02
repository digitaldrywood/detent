package runnertest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
)

func TestAgentControlValidate(t *testing.T) {
	t.Parallel()

	check := func(context.Context) error { return nil }
	tests := []struct {
		name    string
		control runner.AgentControl
		wantErr error
	}{
		{
			name:    "message",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, ThreadID: "thread", TurnID: "turn", Text: "hi", Check: check, Reply: make(chan error, 1)},
		},
		{
			name:    "interrupt",
			control: runner.AgentControl{Kind: runner.AgentControlInterrupt, ThreadID: "thread", TurnID: "turn", Check: check, Reply: make(chan error, 1)},
		},
		{
			name:    "answer",
			control: runner.AgentControl{Kind: runner.AgentControlAnswer, ThreadID: "thread", TurnID: "turn", RequestID: "1001", Check: check, Reply: make(chan error, 1)},
		},
		{
			name:    "nil reply",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, ThreadID: "thread", TurnID: "turn", Check: check},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "unbuffered reply",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, ThreadID: "thread", TurnID: "turn", Check: check, Reply: make(chan error)},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "missing check",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, ThreadID: "thread", TurnID: "turn", Reply: make(chan error, 1)},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "missing thread",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, TurnID: "turn", Check: check, Reply: make(chan error, 1)},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "missing turn",
			control: runner.AgentControl{Kind: runner.AgentControlMessage, ThreadID: "thread", Check: check, Reply: make(chan error, 1)},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "answer without request",
			control: runner.AgentControl{Kind: runner.AgentControlAnswer, ThreadID: "thread", TurnID: "turn", Check: check, Reply: make(chan error, 1)},
			wantErr: runner.ErrInvalidConversationControl,
		},
		{
			name:    "unknown kind",
			control: runner.AgentControl{Kind: runner.AgentControlKind("steer"), ThreadID: "thread", TurnID: "turn", Check: check, Reply: make(chan error, 1)},
			wantErr: runner.ErrUnsupportedConversationControl,
		},
		{
			name:    "empty kind",
			control: runner.AgentControl{ThreadID: "thread", TurnID: "turn", Check: check, Reply: make(chan error, 1)},
			wantErr: runner.ErrUnsupportedConversationControl,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.control.Validate()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Validate() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestAgentConversationControlEffectiveQuestionTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		control *runner.AgentConversationControl
		want    time.Duration
	}{
		{name: "nil control", want: runner.DefaultConversationQuestionTimeout},
		{name: "zero", control: &runner.AgentConversationControl{}, want: runner.DefaultConversationQuestionTimeout},
		{name: "negative", control: &runner.AgentConversationControl{QuestionTimeout: -time.Second}, want: runner.DefaultConversationQuestionTimeout},
		{name: "explicit", control: &runner.AgentConversationControl{QuestionTimeout: time.Minute}, want: time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.control.EffectiveQuestionTimeout(); got != tt.want {
				t.Fatalf("EffectiveQuestionTimeout() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestConversationControlSentinelsAreDistinct(t *testing.T) {
	t.Parallel()

	sentinels := []error{
		runner.ErrStaleConversationControl,
		runner.ErrConversationQuestionExpired,
		runner.ErrUnsupportedConversationControl,
		runner.ErrInvalidConversationControl,
	}
	for i, left := range sentinels {
		for j, right := range sentinels {
			if i != j && errors.Is(left, right) {
				t.Fatalf("sentinel %d matches sentinel %d: %v", i, j, left)
			}
		}
	}
	if runner.DefaultConversationQuestionTimeout != 24*time.Hour {
		t.Fatalf("runner.DefaultConversationQuestionTimeout = %s, want 24h", runner.DefaultConversationQuestionTimeout)
	}
}
