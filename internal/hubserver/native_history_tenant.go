package hubserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func (s *Service) readHistoryTenant(ctx context.Context, scope hubscope.NativeScope, item string, params url.Values) (tracker.Page[tracker.CollaborationEvent], error) {
	ctx = s.runDetailContext(ctx)
	if params.Get("archive_url") == "true" {
		return tracker.Page[tracker.CollaborationEvent]{}, hubapi.NativePublicInvalid("archive_url is not supported for PostgreSQL-backed history")
	}
	if err := hubapi.ValidateNativeQuery(params, "view", "direction", "blocker_attempt_id"); err != nil {
		return tracker.Page[tracker.CollaborationEvent]{}, err
	}
	blockerAttempt := params.Get("blocker_attempt_id")
	view := params.Get("view")
	if view != "" && view != "blockers" && view != "timeline" {
		return tracker.Page[tracker.CollaborationEvent]{}, hubapi.NativePublicInvalid("view supports blockers or timeline")
	}
	newest := params.Get("direction") == "newest"
	if newest && view == "" {
		return tracker.Page[tracker.CollaborationEvent]{}, hubapi.NativePublicInvalid("Newest history requires the timeline or blockers view")
	}
	path := "/api/v2/organizations/" + url.PathEscape(string(scope.Organization)) + "/projects/" + url.PathEscape(string(scope.Project)) + "/work-items/" + url.PathEscape(item) + "/history"
	limit, cursor, key, err := s.readNativePage(ctx, scope, path, params)
	if err != nil {
		return tracker.Page[tracker.CollaborationEvent]{}, err
	}
	boundary := int64(0)
	if newest {
		boundary = 1<<63 - 1
	}
	if cursor.After != "" {
		boundary, err = strconv.ParseInt(cursor.After, 10, 64)
		if err != nil || boundary < 0 {
			return tracker.Page[tracker.CollaborationEvent]{}, hubapi.NativePublicInvalid("History cursor is invalid")
		}
	}

	var records []eventstore.Event
	var hasMore bool
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		workItem, err := r.WorkItem(ctx, scope.Project, tracker.NativeWorkItemID(item))
		if err != nil {
			return err
		}
		if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(workItem.ActorPrincipalID)}) {
			return hubapi.NativeNotFound()
		}
		if blockerAttempt != "" {
			record, err := r.PlanBlockerAnswer(ctx, scope.Project, workItem.NativeID, blockerAttempt)
			if err == nil {
				records = []eventstore.Event{record}
			} else if errors.Is(err, corestore.ErrNotFound) {
				err = nil
			}
			return err
		}
		if newest {
			records, err = r.HistoryEventsBefore(ctx, scope.Project, workItem.NativeID, boundary, limit)
		} else {
			records, err = r.HistoryEvents(ctx, scope.Project, workItem.NativeID, boundary, limit)
		}
		if err != nil || len(records) < limit {
			return err
		}
		last := records[len(records)-1].Sequence
		var lookahead []eventstore.Event
		if newest {
			lookahead, err = r.HistoryEventsBefore(ctx, scope.Project, workItem.NativeID, last, 1)
		} else {
			lookahead, err = r.HistoryEvents(ctx, scope.Project, workItem.NativeID, last, 1)
		}
		hasMore = len(lookahead) != 0
		return err
	})
	if err != nil {
		return tracker.Page[tracker.CollaborationEvent]{}, err
	}
	ctx = s.tenantContentContext(ctx, scope.Organization)
	decodeRunDetail := view != "timeline" && view != "blockers"
	events := make([]tracker.CollaborationEvent, 0, len(records))
	payloads := make([][]byte, 0, len(records))
	for _, record := range records {
		if view == "timeline" && strings.HasPrefix(record.Type, "run.") && record.ActorEnvelopeKnown {
			events = append(events, tracker.CollaborationEvent{ID: record.ID, OrganizationID: record.OrganizationID, ProjectID: record.ProjectID, AggregateType: "issue", AggregateID: record.WorkItemID, AggregateSequence: record.Sequence, Type: record.Type, SchemaVersion: int(record.SchemaVersion), Actor: tracker.Actor{Kind: record.ActorKind, PrincipalID: record.ActorPrincipalID, ViaKey: record.ActorViaKey, DisplayName: record.ActorDisplayName, Agent: record.ActorAgent}, RecordedAt: record.RecordedAt})
			payloads = append(payloads, nil)
			continue
		}
		event, raw, err := s.readTenantCollaborationEventWithDetail(ctx, record, decodeRunDetail)
		if err != nil {
			return tracker.Page[tracker.CollaborationEvent]{}, err
		}
		switch view {
		case "timeline":
			if strings.HasPrefix(event.Type, "run.") {
				event.Data = tracker.CollaborationData{}
			}
		case "blockers":
			data := event.Data
			event.Data = tracker.CollaborationData{Revision: data.Revision, FromState: data.FromState, ToState: data.ToState, Reason: data.Reason}
			if event.Type == "workflow.transitioned" {
				if data.Operation == "operator_stop" {
					event.Data.Operation = data.Operation
				} else if event.Actor.Kind == "runner" {
					if action := workerHumanAction(data.ReasonDetail); action != "" {
						question := workpad.QuestionDetail("", action)
						if len(question) > workpad.MaxFinalSummaryBytes {
							question = workpad.QuestionDetail("", truncateUTF8(action, maxRecordedWorkerHumanActionBytes))
						}
						event.Data.ReasonDetail = question
					}
				}
			}
			if data.Run != nil {
				event.Data.Run = &tracker.NativeRunData{AttemptID: data.Run.AttemptID, FencingToken: data.Run.FencingToken}
			}
		default:
			if event.Data.Run != nil {
				event.Data.Run.Runtime = event.Data.Run.Runtime.WithoutActivitySpans()
			}
		}
		events = append(events, event)
		payloads = append(payloads, raw)
	}
	if err := s.hydrateTenantHistoryRelatedIssues(ctx, scope, events); err != nil {
		return tracker.Page[tracker.CollaborationEvent]{}, err
	}
	page := tracker.Page[tracker.CollaborationEvent]{Items: []tracker.CollaborationEvent{}}
	size := 8192
	for index, event := range events {
		record := records[index]
		raw := payloads[index]
		encoded, err := json.Marshal(event)
		if err != nil {
			return tracker.Page[tracker.CollaborationEvent]{}, err
		}
		if len(encoded) > operatortool.WorkHistoryPageBytes-8192 {
			digest := sha256.Sum256(raw)
			event.Data = tracker.CollaborationData{}
			event.DataOmission = &tracker.HistoryDataOmission{Bytes: len(raw), SHA256: hex.EncodeToString(digest[:])}
			encoded, err = json.Marshal(event)
			if err != nil {
				return tracker.Page[tracker.CollaborationEvent]{}, err
			}
		}
		if size+len(encoded)+1 > operatortool.WorkHistoryPageBytes {
			if len(page.Items) == 0 {
				return tracker.Page[tracker.CollaborationEvent]{}, operatortool.ErrReadUnavailable
			}
			hasMore = true
			break
		}
		size += len(encoded) + 1
		page.Items = append(page.Items, event)
		cursor.After = strconv.FormatInt(record.Sequence, 10)
	}
	if hasMore {
		page.NextCursor, err = encodeNativeCursor(cursor, key)
		if err != nil {
			return tracker.Page[tracker.CollaborationEvent]{}, err
		}
	}
	return page, nil
}

func (s *Service) hydrateTenantHistoryRelatedIssues(ctx context.Context, scope hubscope.NativeScope, events []tracker.CollaborationEvent) error {
	indices := make(map[tracker.NativeWorkItemID][]int)
	for index, event := range events {
		if event.Data.RelatedWorkItemID != "" {
			indices[event.Data.RelatedWorkItemID] = append(indices[event.Data.RelatedWorkItemID], index)
		}
	}
	if len(indices) == 0 {
		return nil
	}
	return s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		organization, err := r.AccessOrganization(ctx)
		if err != nil {
			return err
		}
		for id, positions := range indices {
			item, err := r.WorkItemByNativeID(ctx, id)
			if errors.Is(err, corestore.ErrNotFound) {
				clearTenantHistoryRelation(events, positions)
				continue
			}
			if err != nil {
				return err
			}
			if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(item.ActorPrincipalID)}) {
				clearTenantHistoryRelation(events, positions)
				continue
			}
			targetScope := scope
			targetScope.Project = item.ProjectID
			if err := s.AuthorizeAccessScope(ctx, r, targetScope, false); err != nil {
				if errors.Is(err, auth.ErrHostedIdentity) || errors.Is(err, accessstore.ErrDenied) || hubapi.IsNativeNotFound(err) {
					clearTenantHistoryRelation(events, positions)
					continue
				}
				return err
			}
			record, err := r.ProjectRecord(ctx, item.ProjectID)
			if err != nil {
				if errors.Is(err, corestore.ErrNotFound) {
					clearTenantHistoryRelation(events, positions)
					continue
				}
				return err
			}
			state := ""
			if item.WorkflowStateName != nil {
				state = *item.WorkflowStateName
			}
			terminal := false
			if workflowState := slices.IndexFunc(record.States, func(candidate tracker.NativeState) bool { return candidate.Name == state }); workflowState >= 0 {
				terminal = record.States[workflowState].Terminal
			}
			link := &tracker.NativeDependency{ID: item.NativeID, ProjectID: item.ProjectID, Number: int(item.Number), Title: item.Title, State: state, Terminal: terminal, WebURL: hubrecords.IssueBrowserPath(organization.Slug, record.Core.Slug, int(item.Number))}
			for _, position := range positions {
				events[position].Data.RelatedIssue = link
			}
		}
		return nil
	})
}

func clearTenantHistoryRelation(events []tracker.CollaborationEvent, positions []int) {
	for _, position := range positions {
		events[position].Data.RelatedIssue = nil
		events[position].Data.RelatedWorkItemID = ""
	}
}

func (s *Service) readTenantCollaborationEvent(ctx context.Context, record eventstore.Event) (tracker.CollaborationEvent, []byte, error) {
	return s.readTenantCollaborationEventWithDetail(ctx, record, true)
}

func (s *Service) readTenantCollaborationEventWithDetail(ctx context.Context, record eventstore.Event, decodeRunDetail bool) (tracker.CollaborationEvent, []byte, error) {
	store := s.RunDetailStore()
	if store == nil {
		return tracker.CollaborationEvent{}, nil, hubapi.NativeRunEventStorageUnavailable()
	}
	event, raw, err := eventstore.NewContent(store).EventWithPayload(ctx, record)
	if err != nil {
		return tracker.CollaborationEvent{}, nil, err
	}
	if decodeRunDetail && event.Data.Run != nil {
		var envelope struct {
			Data struct {
				Run json.RawMessage `json:"run"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return tracker.CollaborationEvent{}, nil, err
		}
		if len(envelope.Data.Run) > 0 {
			if err := hubrecords.DecodeRunDetail(ctx, nil, string(envelope.Data.Run), event.Data.Run); err != nil && !errors.Is(err, hubrecords.ErrRunDetailStoreUnavailable) {
				return tracker.CollaborationEvent{}, nil, err
			}
		}
	}
	return event, raw, nil
}
