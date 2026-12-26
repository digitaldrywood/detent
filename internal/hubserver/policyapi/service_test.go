package policyapi

import (
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/changerequest"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestDefaultFollowingReviewPolicy(t *testing.T) {
	t.Parallel()
	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	descriptor, err := workflowconfig.ResolvePolicy(workflowconfig.Workflow{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	manual := DefaultChangeReviewPolicy(descriptor)
	manual.RequireReview = true
	manual.ID = changerequest.PolicyID(manual)
	previous := DefaultChangeReviewPolicy(descriptor)
	previous.PolicyID = "policy_previous"
	previous.ID = changerequest.PolicyID(previous)
	for _, test := range []struct {
		name       string
		current    tracker.ChangeReviewPolicy
		wantFollow bool
	}{
		{name: "preserve manual review on unchanged policy", current: manual},
		{name: "preserve unchanged default", current: DefaultChangeReviewPolicy(descriptor)},
		{name: "seed missing default", wantFollow: true},
		{name: "follow newly approved repository policy", current: previous, wantFollow: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, follow := defaultFollowingReviewPolicy(test.current, descriptor)
			if follow != test.wantFollow {
				t.Fatalf("rewrite review policy = %t, want %t", follow, test.wantFollow)
			}
		})
	}
}

func TestSameTenantProjectPolicyDescriptorContent(t *testing.T) {
	t.Parallel()
	authoredDescriptor := func(contents, revision string) policy.Descriptor {
		t.Helper()
		workflow, err := workflowconfig.ParseProjectDefinition(workflowconfig.ProjectDefinitionSources{
			ConfigPath:   "detent.yaml",
			HasConfig:    true,
			Config:       []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\ngate:\n  run: true\n  required_status_checks: []\n"),
			WorkflowPath: "WORKFLOW.md",
			Workflow:     []byte(contents),
		})
		if err != nil {
			t.Fatal(err)
		}
		descriptor, err := workflowconfig.ResolvePolicy(workflow)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor.Workflow == nil {
			t.Fatal("authored fixture did not resolve repository workflow metadata")
		}
		workflowDescriptor := *descriptor.Workflow
		workflowDescriptor.Revision = revision
		descriptor.Workflow = &workflowDescriptor
		return descriptor.WithID()
	}
	descriptorA := authoredDescriptor("Implement the assigned issue.\n", strings.Repeat("a", 40))
	descriptorObservationA := authoredDescriptor("Implement the assigned issue.\n", strings.Repeat("b", 40))
	if descriptorA.ID != descriptorObservationA.ID || !sameTenantProjectPolicyDescriptorContent(descriptorA, descriptorObservationA) {
		t.Fatal("same authored policy with new workflow provenance did not match")
	}
	gateMismatch := descriptorObservationA
	gateMismatch.Gates.GitHubPullRequest = !gateMismatch.Gates.GitHubPullRequest
	if sameTenantProjectPolicyDescriptorContent(descriptorA, gateMismatch) {
		t.Fatal("policy descriptor comparison accepted a gate mismatch")
	}
	metadataMismatch := descriptorObservationA
	metadataMismatch.Requirements.RequiredTags = []string{"linux"}
	if sameTenantProjectPolicyDescriptorContent(descriptorA, metadataMismatch) {
		t.Fatal("policy descriptor comparison accepted a requirements mismatch")
	}
}
