package changerules

import (
	"math"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ValidatorReviewEvidence struct {
	Issue         tracker.NativeIssue
	SourceSession int64
	SourceMachine string
	Current       tracker.NativeRunData
	Reviews       []tracker.ChangeReview
}

func ValidateValidatorReviewEvidence(scope hubscope.NativeScope, change tracker.ChangeRequest, version tracker.ChangeVersion, request tracker.ReviewChange, evidence ValidatorReviewEvidence, reject func(error, string, string) error) (tracker.MachineID, error) {
	worker := scope.Credential.Scope == hubapi.APIScopeWorker
	implementationReview := request.ImplementationReview != nil
	if request.SecurityAudit != nil {
		return "", hubapi.NativePublicInvalid("security audit review gate has been retired")
	}
	invalid := func(message, field string) error {
		err := hubapi.NativeInvalid(message)
		if worker && request.Validator != nil && !implementationReview {
			return reject(err, "acceptance_validation", field)
		}
		return err
	}
	if implementationReview && request.Validator != nil {
		return "", hubapi.NativePublicInvalid("implementation review and acceptance validation must be separate results")
	}
	if request.Validator == nil && !implementationReview {
		if worker {
			return "", &hubapi.NativeError{Status: 403, Code: "forbidden", Message: "workers may only submit validator reviews", PublicMessage: true}
		}
		return "", nil
	}
	result := request.Validator
	required := version.Policy.Gates.Validator
	if implementationReview {
		result = request.ImplementationReview
		required = version.Policy.Gates.AutomatedReview == gate.AutomatedReviewRequired
	}
	if !worker || !required || change.CurrentVersion != version.ID || !result.Submitted || result.SessionID <= 0 || result.VersionID != version.ID || result.Repository != version.Repository || result.BaseSHA != version.BaseSHA || result.HeadSHA != version.HeadSHA || !changerequest.ValidHash(result.DiffDigest, 64) || math.IsNaN(result.Score) || math.IsInf(result.Score, 0) || result.Score < 0 || result.Score > 1 {
		field := "review"
		switch {
		case !required:
			field = "policy.validator"
		case change.CurrentVersion != version.ID || result.VersionID != version.ID:
			field = "validator.version_id"
		case !result.Submitted:
			field = "validator.submitted"
		case result.SessionID <= 0:
			field = "validator.session_id"
		case result.Repository != version.Repository:
			field = "validator.repository"
		case result.BaseSHA != version.BaseSHA:
			field = "validator.base_sha"
		case result.HeadSHA != version.HeadSHA:
			field = "validator.head_sha"
		case !changerequest.ValidHash(result.DiffDigest, 64):
			field = "validator.diff_digest"
		case math.IsNaN(result.Score) || math.IsInf(result.Score, 0) || result.Score < 0 || result.Score > 1:
			field = "validator.score"
		}
		return "", invalid("validator review must identify the current immutable version and a fresh validator session", field)
	}
	if version.Source != nil && result.DiffDigest != version.Source.DiffSHA256 {
		return "", invalid("review diff differs from the immutable source", "validator.diff_digest")
	}
	issue := evidence.Issue
	workflow, err := config.ApplyNativePolicy(config.Workflow{Config: config.Default()}, version.Policy)
	if err != nil {
		return "", err
	}
	tree := ""
	if version.Validation != nil {
		tree = version.Validation.TreeSHA
	}
	contract, err := config.ResolveIssueContract(workflow.SharedPrompt)
	if err != nil {
		return "", err
	}
	originalVerdict := result.Verdict
	if !implementationReview {
		gate.NormalizeCriterionEvidence(result, contract.AcceptanceCriteria(issue.Body), tree)
		gate.ApplyCriterionPolicy(workflow.Config.Gate.Validator, result)
	}
	decision := ""
	switch result.Verdict {
	case gate.ValidatorVerdictPass:
		decision = "approved"
	case gate.ValidatorVerdictRework:
		decision = "changes_requested"
	case gate.ValidatorVerdictWait:
		decision = "commented"
	}
	if decision == "" || decision != request.Decision {
		field := "decision"
		if originalVerdict != result.Verdict {
			field = "validator.criteria_evidence"
		}
		return "", invalid("validator verdict does not match the review decision", field)
	}
	sourceSession, sourceMachine, current := evidence.SourceSession, evidence.SourceMachine, evidence.Current
	if sourceSession < 0 || sourceMachine == "" {
		return "", hubapi.NativePublicInvalid("review requires the implementing session's recorded identity")
	}
	var currentSession int64
	if current.Runtime != nil && current.Runtime.Activity != nil {
		currentSession = current.Runtime.Activity.SessionID
	}
	validSession := current.Identity != nil && (current.Identity.Role == "code" || current.Identity.Role == "rework") && currentSession != result.SessionID
	if current.FencingToken != request.FencingToken || !validSession || sourceSession == 0 && current.AttemptID == version.AttemptID || current.MachineID == tracker.MachineID(sourceMachine) && sourceSession == result.SessionID {
		return "", invalid("validator review must come from a session separate from the implementing session under its active execution authority", "validator.session_id")
	}
	reviews := evidence.Reviews
	implementationReviewed := version.Policy.Gates.AutomatedReview != gate.AutomatedReviewRequired
	for _, review := range reviews {
		if version.Policy.Gates.AutomatedReview == gate.AutomatedReviewRequired && review.ImplementationReview != nil {
			implementationReviewed = review.Decision == "approved" && review.ImplementationReview.Verdict == gate.ValidatorVerdictPass
		}
		other := review.ImplementationReview
		if implementationReview {
			other = review.Validator
		}
		if other != nil && review.SessionMachineID == current.MachineID && other.SessionID == result.SessionID {
			return "", invalid("implementation review and acceptance validation require separate sessions", "validator.session_id")
		}
	}
	if !implementationReview && !implementationReviewed {
		return "", invalid("acceptance validation requires a passing implementation review before acceptance", "implementation_review")
	}
	return current.MachineID, nil
}
