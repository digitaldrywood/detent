package releasefeed

import (
	"context"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
)

func (s *Delivery) checkReleasePublicationRules(ctx context.Context, plan releaseDeliveryCheck, approved hubrecords.ChangeVersionApproval) error {
	if plan.publishing {
		issue := plan.issue
		if issue.IssueContract != nil && issue.IssueContract.HumanAction != "" || strings.EqualFold(issue.State, "Blocked") || !plan.facts.DependencyReady || connector.DispatchOptOut(issue.Body) {
			return hubapi.NativePublicInvalid("Held delivery cannot publish a release PR")
		}
		for _, state := range plan.project.States {
			if state.Name == issue.State && state.OperatorOnly {
				return hubapi.NativePublicInvalid("Operator-only delivery cannot publish a release PR")
			}
		}
		attempt := plan.attempt.Attempt
		if attempt.ID != "" && attempt.Status == "succeeded" && attempt.WorkItemRevision >= plan.current.Revision && attempt.DispatchGeneration >= plan.current.DispatchGeneration {
			run, err := s.deps.HydrateNativeAttemptTenant(ctx, plan.attempt, s.deps.Clock())
			if err != nil {
				return err
			}
			if s.deps.AnsweredClaimKind(run.NativeRunData, run.Checkpoint) != "" {
				return hubapi.NativePublicInvalid("Delivery retains an unanswered attempt hold")
			}
		}
		content := eventstore.NewContent(s.deps.RunDetailStore())
		sourceVersion, err := content.Version(ctx, plan.sourceVersion)
		if err != nil {
			return err
		}
		if sourceVersion.External != nil {
			prNumber, err := strconv.Atoi(sourceVersion.External.ID)
			if err != nil || prNumber < 1 {
				return hubapi.NativePublicInvalid("Source Change requires an exact PR identity")
			}
		}
	}
	rules := approved.ReviewPolicy
	policy := approved.Policy
	independentReview := rules.RequireReview || policy.Gates.Validator || policy.Gates.AutomatedReview == gate.AutomatedReviewRequired
	if !independentReview {
		return hubapi.NativePublicInvalid("Release delivery requires the project's independent review policy")
	}
	return nil
}
