package claimapi

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type memoryClaimDetails struct {
	objects map[string][]byte
	encoder attachment.ArchiveEncoder
}

func (m *memoryClaimDetails) StoreDetail(_ context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, compressed, err := m.encoder.Prepare(organization, 1, bytes.NewReader(content))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	m.objects[ref.Key] = bytes.Clone(compressed)
	return ref, nil
}

func (m *memoryClaimDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	compressed, ok := m.objects[ref.Key]
	if !ok {
		return nil, corestore.ErrNotFound
	}
	return attachment.DecodeArchive(organization, ref, compressed)
}

func TestHydrateNativeClaimPlanLinkedSourceRequirement(t *testing.T) {
	t.Parallel()
	const (
		organization = tracker.OrganizationID("org_example")
		project      = tracker.ProjectID("prj_example")
		policyID     = "pol_example"
		sourceURL    = "https://github.com/example-org/example-project/issues/169"
	)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	details := &memoryClaimDetails{objects: map[string][]byte{}}
	content := eventstore.NewContent(details)
	descriptor := policy.Descriptor{ID: policyID}
	deps := Deps{
		Details:    func() attachment.DetailStore { return details },
		DetailsFor: func(context.Context) attachment.DetailStore { return details },
	}
	scope := hubscope.NativeScope{Organization: organization, Project: project}
	request := tracker.NativeClaim{PolicyID: policyID}

	if _, err := deps.HydrateNativeClaimPlan(t.Context(), scope, request, now, hubrecords.NativeClaimPlan{
		SnapshotLoaded: true, Policy: policystore.Revision{OrganizationID: organization, ProjectID: project, PolicyID: policyID},
	}, nil); err == nil || incompleteClaimCandidate(err) {
		t.Fatalf("missing shared policy treated as an individual candidate error: %v", err)
	}
	for _, test := range []struct {
		name              string
		sourceKey         string
		versionLinked     bool
		linkedRecordFound bool
	}{
		{name: "cutover github url without linked source", sourceKey: "github:" + sourceURL},
		{name: "live linked source present", versionLinked: true, linkedRecordFound: true},
		{name: "live linked source missing", versionLinked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := tracker.NativeWorkItemID("wi_example")
			issue := tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: organization,
					ProjectID:      project,
					WorkItemID:     id,
					Number:         169,
					Revision:       1,
					Profile:        "native",
				},
				Title: "Example issue",
				State: "Todo",
				Actor: tracker.Actor{Kind: "human", PrincipalID: "example-user"},
			}
			if test.versionLinked {
				issue.LinkedSource = &tracker.LinkedIssueSource{URL: sourceURL, Status: "pending"}
			}
			raw, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
				OrganizationID: organization,
				ProjectID:      project,
				WorkItemID:     id,
				RecordID:       string(id),
				Revision:       1,
			}, raw)
			if err != nil {
				t.Fatal(err)
			}
			var sourceKey *string
			if test.sourceKey != "" {
				sourceKey = new(test.sourceKey)
			}
			plan := hubrecords.NativeClaimPlan{
				SnapshotLoaded: true,
				Project:        projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project, Profile: "native"}},
				Policy:         policystore.Revision{OrganizationID: organization, ProjectID: project, PolicyID: policyID, GitHubPullRequest: new(false)},
				Candidate:      claimstore.Candidate{OrganizationID: organization, ProjectID: project, WorkItemID: id, ID: 169, Revision: 1, State: "Todo"},
				Item: corestore.WorkItem{
					OrganizationID:    organization,
					ID:                169,
					NativeID:          id,
					ProjectID:         project,
					Number:            169,
					Revision:          1,
					NativeSourceKey:   sourceKey,
					Title:             "Example issue",
					ActorKind:         new("human"),
					ActorPrincipalID:  new("example-user"),
					WorkflowStateName: new("Todo"),
				},
				Version: version,
			}
			if test.linkedRecordFound {
				plan.LinkedRecord = &eventstore.LinkedSource{OrganizationID: organization, ProjectID: project, WorkItemID: id, URL: sourceURL}
			}

			hydrated, err := deps.HydrateNativeClaimPlan(t.Context(), scope, request, now, plan, &descriptor)
			if err != nil {
				t.Fatalf("HydrateNativeClaimPlan error = %v", err)
			}
			if got := hydrated.Linked != nil; got != test.linkedRecordFound {
				t.Fatalf("linked present = %t, want %t", got, test.linkedRecordFound)
			}
			if got := hydrated.Issue.LinkedSource != nil; got != test.linkedRecordFound {
				t.Fatalf("issue linked source present = %t, want %t", got, test.linkedRecordFound)
			}
		})
	}
}
