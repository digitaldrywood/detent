package runner

import "testing"

func TestConversationPreferencesDoNotOverwriteModelOnNonCatalogBackend(t *testing.T) {
	t.Parallel()
	const (
		codexModel = "gpt-6.2-astra"
		stageModel = "gemini-4-neon-medium"
	)

	for _, test := range []struct {
		name         string
		backend      AgentBackend
		initialModel string
		prefs        ConversationPreferences
		wantModel    string
		wantEffort   string
		wantReadOnly bool
	}{
		{
			name:         "non-catalog backend ignores preference model with empty initial model",
			backend:      nonCatalogAgentBackend{},
			initialModel: "",
			prefs:        ConversationPreferences{Model: codexModel, ReasoningEffort: "high", Access: "read_only"},
			wantModel:    "",
			wantEffort:   "high",
			wantReadOnly: true,
		},
		{
			name:         "non-catalog backend preserves stage model against preference model",
			backend:      nonCatalogAgentBackend{},
			initialModel: stageModel,
			prefs:        ConversationPreferences{Model: codexModel, ReasoningEffort: "low"},
			wantModel:    stageModel,
			wantEffort:   "low",
		},
		{
			name:         "catalog backend applies preference model",
			backend:      &catalogAgentBackend{},
			initialModel: "",
			prefs:        ConversationPreferences{Model: codexModel, ReasoningEffort: "high"},
			wantModel:    codexModel,
			wantEffort:   "high",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			base := AgentTurnRequest{Model: test.initialModel, ReasoningEffort: "medium"}
			applied := applyConversationPreferences(base, test.prefs, test.backend)
			if applied.Model != test.wantModel || applied.ReasoningEffort != test.wantEffort || applied.ReadOnly != test.wantReadOnly {
				t.Fatalf("applyConversationPreferences() = %+v, want model=%q effort=%q readOnly=%t", applied, test.wantModel, test.wantEffort, test.wantReadOnly)
			}

			session := newFakeConversationSession()
			session.preferences = test.prefs
			conv := newTestConversationRun(session)
			prepared := prepareConversationTurn(conv, base, test.backend)
			if prepared.Model != test.wantModel || prepared.ReasoningEffort != test.wantEffort || prepared.ReadOnly != test.wantReadOnly {
				t.Fatalf("prepareConversationTurn() = %+v, want model=%q effort=%q readOnly=%t", prepared, test.wantModel, test.wantEffort, test.wantReadOnly)
			}
		})
	}
}
