package boardops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	workBoardClosedPage   = 20
	workBoardMaxLanes     = 64
	workBoardCompactBytes = operatortool.MaxResultBytes - 16<<10
)

func DefaultWorkBoardState() boardview.SavedViewState {
	return boardview.SavedViewState{View: "board", Tab: "all", Sort: "default", CompletedWindow: "24h"}
}

func workBoardLaneNames(values []string) ([]string, bool) {
	if len(values) > workBoardMaxLanes {
		return nil, false
	}
	names := []string{}
	for _, name := range values {
		if name == "" || len(name) > 256 || slices.Contains(names, name) {
			return nil, false
		}
		names = append(names, name)
	}
	return names, true
}

func ParseWorkBoardRequest(params url.Values) (WorkBoardRequest, error) {
	request := WorkBoardRequest{params: params, state: DefaultWorkBoardState()}
	invalid := hubapi.NativePublicInvalid("Invalid board view")
	for key, values := range params {
		switch key {
		case "project", "item", "lane", "exclude_lane":
		case "state", "lanes", "cursor", "format":
			if len(values) != 1 {
				return request, invalid
			}
		default:
			return request, invalid
		}
	}
	if raw, found := params["state"]; found {
		if len(raw[0]) > boardview.MaxSavedViewBytes {
			return request, invalid
		}
		request.state = boardview.SavedViewState{}
		decoder := json.NewDecoder(strings.NewReader(raw[0]))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request.state); err != nil {
			return request, invalid
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return request, invalid
		}
	}
	ids := params["project"]
	if len(ids) > viewstore.BoardViewMaxProjects || len(params["item"]) > viewstore.BoardViewMaxItems {
		return request, invalid
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || len(id) > 512 || seen[id] {
			return request, invalid
		}
		seen[id] = true
		request.projects = append(request.projects, tracker.ProjectID(id))
	}
	if !boardview.ValidSavedView(boardview.SavedView{Name: "Work", Scope: "personal", ProjectIDs: []string{"board"}, State: request.state}) || request.state.View != "board" || strings.TrimSpace(request.state.Q) != "" || request.state.CompletedFrom != "" || request.state.CompletedTo != "" {
		return request, invalid
	}
	for _, id := range params["item"] {
		if id == "" || len(id) > 512 {
			return request, invalid
		}
		request.items = append(request.items, tracker.NativeWorkItemID(id))
	}
	var ok bool
	if request.lanes.Include, ok = workBoardLaneNames(params["lane"]); !ok {
		return request, hubapi.NativePublicInvalid("lane and exclude_lane accept at most 64 distinct names of at most 256 bytes")
	}
	if request.lanes.Exclude, ok = workBoardLaneNames(params["exclude_lane"]); !ok {
		return request, hubapi.NativePublicInvalid("lane and exclude_lane accept at most 64 distinct names of at most 256 bytes")
	}
	request.lanes.Preset = params.Get("lanes")
	if request.lanes.Preset == "" {
		request.lanes.Preset = viewstore.LanesOpen
		if len(request.lanes.Include) > 0 {
			request.lanes.Preset = viewstore.LanesAll
		}
	}
	if !viewstore.ValidLanePreset(request.lanes.Preset) {
		return request, hubapi.NativePublicInvalid("lanes must be open, active or all")
	}
	switch params.Get("format") {
	case "", "full":
	case "compact":
		request.Budget = workBoardCompactBytes
	default:
		return request, hubapi.NativePublicInvalid("format must be full or compact")
	}
	request.cursor = params.Get("cursor")
	if request.cursor != "" && len(request.lanes.Include) != 1 {
		return request, hubapi.NativePublicInvalid("cursor requires exactly one lane")
	}
	if len(request.items) > 0 && (len(request.projects) == 0 || request.cursor != "" || len(request.lanes.Include) > 0 || len(request.lanes.Exclude) > 0 || params.Has("lanes")) {
		return request, invalid
	}
	return request, nil
}

type workBoardCursorState struct {
	cursor      workpage.Cursor
	key         []byte
	closedAfter *viewstore.BoardClosedPosition
}

func (s *Service) validateWorkBoardCursor(ctx context.Context, scope hubscope.NativeScope, request WorkBoardRequest) (workBoardCursorState, error) {
	if request.cursor == "" {
		return workBoardCursorState{}, nil
	}
	cursorParams := url.Values{"project": request.params["project"], "state": request.params["state"], "cursor": {request.cursor}}
	_, cursor, key, err := s.deps.ReadNativePageLimit(ctx, scope, "/work-board", cursorParams, viewstore.BoardViewMaxPage, workBoardClosedPage)
	if err != nil {
		return workBoardCursorState{}, err
	}
	state := workBoardCursorState{cursor: cursor, key: key}
	if position := cursor.Issues; position != nil {
		if position.State != request.lanes.Include[0] {
			return workBoardCursorState{}, corestore.ErrInvalidCursor
		}
		after := &viewstore.BoardClosedPosition{Identifier: position.Identifier}
		if position.Activity != "" {
			at, err := time.Parse(time.RFC3339Nano, position.Activity)
			if err != nil {
				return workBoardCursorState{}, corestore.ErrInvalidCursor
			}
			after.ClosedAt = &at
		}
		state.closedAfter = after
	}
	return state, nil
}

func (s *Service) WorkBoard(c echo.Context) error {
	ctx := c.Request().Context()
	credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
	if !ok {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	params, err := s.deps.NativeReadQuery(c)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	request, err := ParseWorkBoardRequest(params)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	organization := c.Param("organization")
	if !s.canReadWorkBoard(credential, organization) {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(organization), Credential: credential}
	cursorState, err := s.validateWorkBoardCursor(ctx, scope, request)
	if err != nil {
		return s.deps.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	encoding := boardview.NegotiateEncoding(c.Request())
	if encoding == boardview.EncodingUnacceptable {
		if err := s.validateWorkBoardBeforeNotAcceptable(ctx, scope, request); err != nil {
			return s.deps.NativeAPIError(c, hubapi.ProjectRecordError(err))
		}
		boardview.WriteNotAcceptable(c.Response())
		return nil
	}
	view, err := s.readWorkBoardWithCursor(ctx, scope, request, cursorState)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	if view.Compact != nil {
		return boardview.RespondWithEncoding(c.Response(), c.Request(), http.StatusOK, view.Compact, encoding)
	}
	return boardview.RespondWithEncoding(c.Response(), c.Request(), http.StatusOK, view, encoding)
}

func selectBoardProjects(allowed, requested []tracker.ProjectID) ([]tracker.ProjectID, []tracker.ProjectID, error) {
	var selected, unavailable []tracker.ProjectID
	if len(requested) == 0 {
		selected = allowed
	}
	for _, id := range requested {
		if slices.Contains(allowed, id) {
			selected = append(selected, id)
		} else {
			unavailable = append(unavailable, id)
		}
	}
	if len(selected) > viewstore.BoardViewMaxProjects {
		return nil, nil, hubapi.NativePublicInvalid("Name at most 500 projects")
	}
	return selected, unavailable, nil
}

func (s *Service) validateWorkBoardBeforeNotAcceptable(ctx context.Context, scope hubscope.NativeScope, request WorkBoardRequest) error {
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	checkLanes := len(request.items) == 0 && (len(request.lanes.Include) > 0 || len(request.lanes.Exclude) > 0)
	for attempt := range 2 {
		entry, cached, err := s.boardAllowedProjects(ctx, scope)
		if err != nil {
			return err
		}
		selected, _, err := selectBoardProjects(entry.allowed, request.projects)
		if err != nil {
			return err
		}
		if !cached && !checkLanes {
			if len(selected) == 0 {
				return hubapi.NativeNotFound()
			}
			return nil
		}
		var stale bool
		var projects []boardview.Project
		err = repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
			if cached {
				var current boardAccessEntry
				if err := s.boardAccessRevisions(ctx, reader, scope, &current); err != nil {
					return err
				}
				if current.revisions != entry.revisions {
					stale = true
					return nil
				}
			}
			if len(selected) == 0 || !checkLanes {
				return nil
			}
			projects = make([]boardview.Project, 0, len(selected))
			for _, id := range selected {
				record, err := reader.ProjectRecord(ctx, id)
				if errors.Is(err, corestore.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if record.Core.DeletedAt != nil {
					continue
				}
				projects = append(projects, boardview.Project{Project: tracker.NativeProject{ID: id, States: record.States}})
			}
			return nil
		})
		if err != nil {
			return err
		}
		if stale {
			s.deps.AccessCache.drop(boardAccessKey(scope))
			if attempt == 1 {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			continue
		}
		if len(selected) == 0 {
			return hubapi.NativeNotFound()
		}
		if checkLanes {
			if name := request.lanes.Unknown(projects); name != "" {
				return hubapi.NativePublicInvalid("Unknown lane " + strconv.Quote(name))
			}
		}
		return nil
	}
	return hubapi.NativeWorkItemStorageUnavailable()
}

func (s *Service) canReadWorkBoard(credential hubapi.APICredential, organization string) bool {
	if organization != s.deps.AppOrganizationID() || credential.Scope == hubapi.APIScopeWorker || credential.Runner.RunnerID != "" {
		return false
	}
	if credential.HostedRole == "reporter" {
		scope := hubscope.NativeScope{Organization: tracker.OrganizationID(organization), Credential: credential}
		if scope.Actor().PrincipalID == "" {
			return false
		}
	}
	return true
}

func (s *Service) ReadWorkBoardFor(ctx context.Context, credential hubapi.APICredential, organization string, request WorkBoardRequest) (WorkBoardView, error) {
	if !s.canReadWorkBoard(credential, organization) {
		return WorkBoardView{}, hubapi.NativeNotFound()
	}
	if s.deps.TenantRepository == nil {
		return WorkBoardView{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(organization), Credential: credential}
	cursorState, err := s.validateWorkBoardCursor(ctx, scope, request)
	if err != nil {
		return WorkBoardView{}, hubapi.ProjectRecordError(err)
	}
	return s.readWorkBoardWithCursor(ctx, scope, request, cursorState)
}

func (s *Service) readWorkBoardWithCursor(ctx context.Context, scope hubscope.NativeScope, request WorkBoardRequest, cursorState workBoardCursorState) (WorkBoardView, error) {
	if s.deps.TenantRepository == nil {
		return WorkBoardView{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	view, err := s.readWorkBoard(ctx, scope, request, cursorState)
	if err != nil {
		return WorkBoardView{}, hubapi.ProjectRecordError(err)
	}
	return view, nil
}

func (s *Service) readWorkBoard(ctx context.Context, scope hubscope.NativeScope, request WorkBoardRequest, cursorState workBoardCursorState) (WorkBoardView, error) {
	window, err := shippedWindow(request.state.CompletedWindow)
	if err != nil {
		return WorkBoardView{}, err
	}
	now := s.deps.Clock()
	selection := viewstore.BoardViewSelection{WindowAsOf: &now, Items: request.items, Archived: request.state.Archived, CredentialID: scope.Credential.ID, PrincipalID: scope.Credential.HostedPrincipal,
		ClosedPage: workBoardClosedPage, LanePreset: request.lanes.Preset, IncludeLanes: request.lanes.Include, ExcludeLanes: request.lanes.Exclude, ClosedAfter: cursorState.closedAfter}
	if scope.Credential.Hosted != nil {
		selection.UserID = scope.Credential.Hosted.Subject
	}
	if scope.Credential.HostedRole == "reporter" {
		if selection.Reporter = scope.Actor().PrincipalID; selection.Reporter == "" {
			return WorkBoardView{}, hubapi.NativeNotFound()
		}
	}
	cursorParams := url.Values{"project": request.params["project"], "state": request.params["state"], "cursor": {request.cursor}}
	cursor := cursorState.cursor
	key := cursorState.key
	pageCursor := func() (err error) {
		if key == nil {
			_, cursor, key, err = s.deps.ReadNativePageLimit(ctx, scope, "/work-board", cursorParams, viewstore.BoardViewMaxPage, workBoardClosedPage)
		}
		return err
	}
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return WorkBoardView{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	var rows viewstore.BoardViewRows
	var entry boardAccessEntry
	var unavailable []tracker.ProjectID
	for attempt := range 2 {
		if entry, _, err = s.boardAllowedProjects(ctx, scope); err != nil {
			return WorkBoardView{}, err
		}
		selection.Allowed = entry.allowed
		if selection.Projects, unavailable, err = selectBoardProjects(entry.allowed, request.projects); err != nil {
			return WorkBoardView{}, err
		}
		err = repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
			model, ok := reader.(interface {
				BoardView(context.Context, viewstore.BoardViewSelection) (viewstore.BoardViewRows, error)
			})
			if !ok {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			rows, err = model.BoardView(ctx, selection)
			return err
		})
		if err != nil {
			return WorkBoardView{}, err
		}
		if boardViewRevisions(rows) == entry.revisions {
			if len(selection.Projects) == 0 {
				return WorkBoardView{}, hubapi.NativeNotFound()
			}
			break
		}
		s.deps.AccessCache.drop(boardAccessKey(scope))
		if attempt == 1 {
			return WorkBoardView{}, hubapi.NativeWorkItemStorageUnavailable()
		}
	}
	assembled, positions, err := boardview.Assemble(scope, len(request.items) > 0, rows, window, now, workBoardClosedPage)
	if err != nil {
		return WorkBoardView{}, err
	}
	if len(request.items) == 0 {
		if name := request.lanes.Unknown(assembled.Projects); name != "" {
			return WorkBoardView{}, hubapi.NativePublicInvalid("Unknown lane " + strconv.Quote(name))
		}
	}
	view := WorkBoardView{Projects: assembled.Projects, Cards: assembled.Cards, Lanes: []boardview.Lane{}}
	for i := range view.Cards {
		view.Cards[i].Issue = boardview.IssueCollections(view.Cards[i].Issue)
		view.Cards[i].StatusLine = viewstore.StatusLine(view.Cards[i])
	}
	raw, err := json.Marshal([]any{scope.Organization, scope.Credential.ID, selection.UserID, scope.Credential.HostedRole, entry.revisions, scope.Credential.EntryKey})
	if err != nil {
		return WorkBoardView{}, err
	}
	digest := sha256.Sum256(raw)
	view.GrantVersion = hex.EncodeToString(digest[:])
	encode := func(position boardview.Cursor) (string, error) {
		if err := pageCursor(); err != nil {
			return "", err
		}
		next := cursor
		next.Issues = &workpage.IssuePosition{State: position.State, Identifier: position.Identifier}
		if position.ClosedAt != nil {
			next.Issues.Activity = position.ClosedAt.UTC().Format(time.RFC3339Nano)
		}
		return workpage.Encode(next, key)
	}
	if request.Budget == 0 {
		view.Lanes, err = boardview.LaneCursors(positions, encode)
		return view, err
	}
	for budget := request.Budget; ; {
		compact, cut, err := boardview.Compact(scope.Organization, now, assembled, positions, request.lanes, unavailable, budget)
		if errors.Is(err, boardview.ErrTooLarge) {
			return WorkBoardView{}, hubapi.NativePublicInvalid("This board exceeds the result limit; name fewer projects or lanes")
		}
		if err != nil {
			return WorkBoardView{}, err
		}
		if view.Lanes, err = boardview.LaneCursors(cut, encode); err != nil {
			return WorkBoardView{}, err
		}
		for i, continuation := range compact.Continuations {
			for _, lane := range view.Lanes {
				if lane.State == continuation.State {
					compact.Continuations[i].NextCursor = lane.NextCursor
				}
			}
		}
		raw, err := json.Marshal(compact)
		if err != nil {
			return WorkBoardView{}, err
		}
		if len(raw) <= request.Budget {
			view.Compact = &compact
			return view, nil
		}
		budget -= len(raw) - request.Budget + 512
	}
}

func boardViewRevisions(rows viewstore.BoardViewRows) [4]int64 {
	var revisions [4]int64
	for _, row := range rows.Rows {
		if row.Kind != "access" {
			continue
		}
		for i := range revisions {
			if row.Int[i] != nil {
				revisions[i] = *row.Int[i]
			}
		}
	}
	return revisions
}
