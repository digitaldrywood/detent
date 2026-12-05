package runobserve

type AgentTokenUsage struct {
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	TotalTokens           int64
	ThreadTotal           *AgentTokenCounts
	Last                  *AgentTokenCounts
	ModelContextWindow    *int64
}

type AgentTokenCounts struct {
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	TotalTokens           int64
}

type sessionTokenUsage struct {
	resumed         bool
	prior           *AgentTokenCounts
	baseline        *AgentTokenCounts
	lastThreadTotal *AgentTokenCounts
}

func NewSessionTokenUsage(resumed bool) *sessionTokenUsage {
	return NewSessionTokenUsageWithBaseline(resumed, nil)
}

func NewSessionTokenUsageWithBaseline(resumed bool, prior *AgentTokenCounts) *sessionTokenUsage {
	return &sessionTokenUsage{resumed: resumed, prior: CloneAgentTokenCounts(prior)}
}

func (s *sessionTokenUsage) LastThreadTotal() *AgentTokenCounts {
	return CloneAgentTokenCounts(s.lastThreadTotal)
}

func (s *sessionTokenUsage) Normalize(tokens AgentTokenUsage) AgentTokenUsage {
	if tokens.ThreadTotal == nil {
		if s.lastThreadTotal != nil {
			base := AgentTokenCounts{}
			if s.baseline != nil {
				base = *s.baseline
			}
			s.lastThreadTotal = &AgentTokenCounts{
				InputTokens:           max(s.lastThreadTotal.InputTokens, base.InputTokens+tokens.InputTokens),
				CachedInputTokens:     max(s.lastThreadTotal.CachedInputTokens, base.CachedInputTokens+tokens.CachedInputTokens),
				OutputTokens:          max(s.lastThreadTotal.OutputTokens, base.OutputTokens+tokens.OutputTokens),
				ReasoningOutputTokens: max(s.lastThreadTotal.ReasoningOutputTokens, base.ReasoningOutputTokens+tokens.ReasoningOutputTokens),
				TotalTokens:           max(s.lastThreadTotal.TotalTokens, base.TotalTokens+tokens.TotalTokens),
			}
		}
		return tokens
	}
	threadTotal := *tokens.ThreadTotal
	s.lastThreadTotal = &threadTotal
	if !s.resumed {
		return agentTokenUsageWithCounts(tokens, threadTotal)
	}
	if s.baseline == nil {
		baseline := AgentTokenCounts{}
		switch {
		case tokens.Last != nil:
			baseline = subtractAgentTokenCounts(threadTotal, *tokens.Last)
		case s.prior != nil:
			baseline = *s.prior
		}
		s.baseline = &baseline
	}
	return agentTokenUsageWithCounts(tokens, subtractAgentTokenCounts(threadTotal, *s.baseline))
}

func agentTokenUsageWithCounts(tokens AgentTokenUsage, counts AgentTokenCounts) AgentTokenUsage {
	tokens.InputTokens = counts.InputTokens
	tokens.CachedInputTokens = counts.CachedInputTokens
	tokens.OutputTokens = counts.OutputTokens
	tokens.ReasoningOutputTokens = counts.ReasoningOutputTokens
	tokens.TotalTokens = counts.TotalTokens
	return tokens
}

func subtractAgentTokenCounts(total AgentTokenCounts, baseline AgentTokenCounts) AgentTokenCounts {
	return AgentTokenCounts{
		InputTokens:           max(0, total.InputTokens-baseline.InputTokens),
		CachedInputTokens:     max(0, total.CachedInputTokens-baseline.CachedInputTokens),
		OutputTokens:          max(0, total.OutputTokens-baseline.OutputTokens),
		ReasoningOutputTokens: max(0, total.ReasoningOutputTokens-baseline.ReasoningOutputTokens),
		TotalTokens:           max(0, total.TotalTokens-baseline.TotalTokens),
	}
}

func CloneAgentTokenCounts(tokens *AgentTokenCounts) *AgentTokenCounts {
	if tokens == nil {
		return nil
	}
	clone := *tokens
	return &clone
}
