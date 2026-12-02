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
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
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

type singleBoardCandidateRepository struct {
	tenantstore.Repository
	tenantstore.SnapshotRepository
	candidate viewstore.BoardCandidate
	served    bool
	done      bool
}

func (r *singleBoardCandidateRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	if r.served && !r.done {
		return r.Repository.ReadTenant(ctx, organization, workload, read)
	}
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		return read(singleBoardCandidateReader{Reader: reader, repo: r})
	})
}

func (r *singleBoardCandidateRepository) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	r.done = true
	return r.Repository.WriteTenant(ctx, organization, workload, write)
}

type singleBoardCandidateReader struct {
	tenantstore.Reader
	repo *singleBoardCandidateRepository
}

func (r singleBoardCandidateReader) NextBoardCandidate(_ context.Context, _ tracker.NativeWorkItemID, _ ...tracker.NativeWorkItemID) (viewstore.BoardCandidate, error) {
	if r.repo.served {
		return viewstore.BoardCandidate{}, corestore.ErrNotFound
	}
	r.repo.served = true
	candidate := r.repo.candidate
	candidate.Required = true
	return candidate, nil
}

func (s *Service) refreshBoardRecord(ctx context.Context, organization tracker.OrganizationID, candidate viewstore.BoardCandidate, now time.Time) error {
	originalOrg := s.localOrganization
	originalClock := s.config.Clock
	originalCursor := s.boardRefreshCursor
	originalRepo := s.config.TenantRepository
	s.localOrganization = string(organization)
	s.config.Clock = func() time.Time { return now }
	s.boardRefreshCursor = ""
	if candidate.WorkItemID != "" {
		if snap, ok := originalRepo.(tenantstore.SnapshotRepository); ok {
			s.config.TenantRepository = &singleBoardCandidateRepository{Repository: originalRepo, SnapshotRepository: snap, candidate: candidate}
		}
	}
	defer func() {
		s.localOrganization = originalOrg
		s.config.Clock = originalClock
		s.boardRefreshCursor = originalCursor
		s.config.TenantRepository = originalRepo
	}()
	for range 32 {
		if err := s.maintainBoardRecords(ctx); err != nil {
			return err
		}
		if s.boardRefreshCursor == "" {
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
