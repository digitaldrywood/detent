package scenariotest

import (
	"context"
	"strings"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type HubclientFixtureConnector struct {
	*NativeConnector
	admin              *NativeClient
	Worker             *NativeConnector
	AfterCurrentReview func(context.Context, string)
}

func (c *HubclientFixtureConnector) UpdateIssueState(ctx context.Context, id, state string) error {
	reason := strings.ReplaceAll(connector.LaneTransitionReasonDetail(ctx), " ", "_")
	if reason == "recorded_blocker_recovery" || reason == "dependency_auto_unblock" {
		return c.Worker.SetIntakeIssueState(ctx, id, state)
	}
	mutation := tracker.MutationForContext(ctx, api.NativeMutationKey().IdempotencyKey)
	mutation = c.Worker.NativeClient().FencedMutation(ctx, tracker.NativeWorkItemID(id), mutation)
	if mutation.LeaseID != "" {
		return c.Worker.SetIntakeIssueState(ctx, id, state)
	}
	item, err := c.admin.Issue(ctx, tracker.NativeWorkItemID(id))
	if err != nil || item.State == state {
		return err
	}
	_, err = c.admin.Transition(ctx, item.WorkItemID, tracker.Transition{Mutation: mutation, ExpectedRevision: item.Revision, State: state, Reason: "user_requested", ReasonDetail: connector.LaneTransitionReasonDetail(ctx)})
	return err
}

func (c *HubclientFixtureConnector) ReadChangeReview(ctx context.Context, id, change, version, head string) (connector.ChangeReview, error) {
	review, err := c.NativeConnector.ReadChangeReview(ctx, id, change, version, head)
	if err == nil && review.Current && c.AfterCurrentReview != nil {
		c.AfterCurrentReview(ctx, id)
	}
	return review, err
}
