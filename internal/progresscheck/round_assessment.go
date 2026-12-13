package progresscheck

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type RoundAssessment struct {
	Action      string
	NextPhase   string
	Reason      string
	HumanAction string
}

type RoundEvidence struct {
	Phase, Head, Tree, Signature string
	Criteria                     []gate.CriterionEvidence
	CriteriaRevision             string
	ProviderError                error
}

func RoundEvidenceInput(e RoundEvidence, assessment RoundAssessment) (RoundAssessment, RoundInput, error) {
	assessment.Reason, _ = runtimeoutput.Diagnostic(tracker.RedactGateOutput(assessment.Reason), 512)
	if assessment.Reason == "" {
		switch assessment.Action {
		case RoundDone:
			assessment.Reason = "Completed with verified landing."
		case RoundHumanAction:
			assessment.Reason = "Waiting for explicit human action."
		default:
			assessment.Reason = "Proceeding to " + assessment.NextPhase + "."
		}
	}
	input := RoundInput{
		RoundID: uuid.NewString(), Phase: e.Phase, Action: assessment.Action, HeadSHA: e.Head, TreeSHA: e.Tree,
		Reason: assessment.Reason, NextPhase: assessment.NextPhase, FailureSignature: e.Signature, HumanAction: assessment.HumanAction,
		CriteriaRevision: e.CriteriaRevision, Criteria: e.Criteria[:min(len(e.Criteria), MaxReceipts)],
	}
	var providerTimeout *sessiontimeout.Error
	if errors.As(e.ProviderError, &providerTimeout) && providerTimeout.Valid() {
		input.ProviderTimeout = providerTimeout
	}
	for {
		serialized, err := json.Marshal(input)
		if err != nil {
			return RoundAssessment{}, RoundInput{}, fmt.Errorf("encode round verdict: %w", err)
		}
		if len(serialized) <= MaxOutputBytes {
			return assessment, input, nil
		}
		if len(input.Criteria) == 0 {
			return RoundAssessment{}, RoundInput{}, errors.New("round verdict exceeds the publication bound")
		}
		input.Criteria = input.Criteria[:len(input.Criteria)-1]
	}
}
