package hubserver

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func readTestWorkBoard(t *testing.T, ctx context.Context, service *Service, scope hubscope.NativeScope, state savedWorkState, projects ...tracker.ProjectID) workBoardView {
	t.Helper()
	if len(projects) == 0 {
		projects = []tracker.ProjectID{scope.Project}
	}
	request, err := parseWorkBoardRequest(boardViewParams(t, state, projects))
	if err != nil {
		t.Fatal(err)
	}
	view, err := readWorkBoardScope(ctx, service, scope, request)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func readWorkBoardScope(ctx context.Context, service *Service, scope hubscope.NativeScope, request workBoardRequest) (workBoardView, error) {
	original := service.localOrganization
	if service.appOrganizationID() != string(scope.Organization) {
		service.localOrganization = string(scope.Organization)
		defer func() { service.localOrganization = original }()
	}
	return service.readWorkBoardFor(ctx, scope.Credential, string(scope.Organization), request)
}

func testBoardProjectionRecord(item corestore.WorkItem, project projectstore.Record, lease *leasestore.ObservedLease, card tracker.NativeBoardCard) viewstore.BoardRecord {
	issue := card.Issue
	position := viewstore.BoardPosition{Lane: 2147483647, State: issue.State, Priority: 4, ActivityMissing: issue.LastActivityAt.IsZero(), Identifier: string(issue.ProjectID) + "#" + strconv.Itoa(issue.Number)}
	dispatchable := false
	for index, state := range project.States {
		if state.Name == issue.State {
			position.Lane = index
			dispatchable = state.Dispatchable
			break
		}
	}
	if issue.Priority != nil && *issue.Priority >= 0 && *issue.Priority <= 3 {
		position.Priority = *issue.Priority
	}
	if issue.Terminal {
		position.Priority = 0
	}
	if !issue.LastActivityAt.IsZero() {
		position.Activity = &issue.LastActivityAt
	}
	record := viewstore.BoardRecord{OrganizationID: issue.OrganizationID, ProjectID: issue.ProjectID, WorkItemID: issue.WorkItemID, SourceRevision: item.Revision, SourceEventSequence: item.EventSequence, SourceProjectRevision: project.Core.ContentSettingsRevision, Position: position, Archived: issue.Archived, Terminal: issue.Terminal, Running: false, Dispatchable: dispatchable, ClosedAt: issue.ClosedAt, ActorPrincipalID: issue.Actor.PrincipalID, IssueType: issue.Type, Priority: issue.Priority, CreatedAt: issue.CreatedAt, UpdatedAt: issue.UpdatedAt, Labels: issue.Labels, Assignees: issue.Assignees}
	record.Display = viewstore.BoardDisplay{Ready: true, Provenance: issue.Provenance, Title: issue.Title, Number: issue.Number, Actor: issue.Actor, Reason: issue.LatestTransitionReason, StatusLine: card.StatusLine, Attempt: card.Attempt, Execution: card.Execution, Change: card.Change}
	record.Display.Actor.PrincipalID = ""
	if issue.Verification != nil {
		record.VerificationState = issue.Verification.State
	}
	record.Display.Exact = boardview.ExactDisplay(record, card)
	if card.Execution != nil && lease != nil {
		record.Running = !issue.Terminal && card.Execution.Running
		record.ExpiresAt = &card.Execution.ExpiresAt
		record.ExecutionFence = lease.FencingToken
	}
	return record
}

func (s *Service) refreshBoardRecord(ctx context.Context, organization tracker.OrganizationID, candidate viewstore.BoardCandidate, now time.Time) error {
	if candidate.WorkItemID != "" {
		return s.boardOps().RefreshBoardRecord(ctx, organization, candidate, now)
	}
	originalClock := s.config.Clock
	s.config.Clock = func() time.Time { return now }
	defer func() { s.config.Clock = originalClock }()
	cursor := ""
	for range 32 {
		if err := s.boardOps().MaintainBoardRecords(ctx, organization, &cursor); err != nil {
			return err
		}
		if cursor == "" {
			return nil
		}
	}
	return nil
}

func testBoardWork(view workBoardView) *tracker.NativeWorkSummary {
	if len(view.Projects) == 0 {
		return nil
	}
	return view.Projects[0].Work
}

func boardViewParams(t *testing.T, state savedWorkState, projects []tracker.ProjectID, items ...tracker.NativeWorkItemID) url.Values {
	t.Helper()
	if state.Tab == "" {
		state.Tab = "all"
	}
	if state.Sort == "" {
		state.Sort = "default"
	}
	if state.CompletedWindow == "" {
		state.CompletedWindow = "24h"
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	params := url.Values{"state": {string(raw)}}
	for _, id := range projects {
		params.Add("project", string(id))
	}
	for _, id := range items {
		params.Add("item", string(id))
	}
	return params
}
