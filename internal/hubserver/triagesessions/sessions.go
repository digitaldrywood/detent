package triagesessions

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type TriageSessionResponse struct {
	Session    corestore.TriageSession `json:"session"`
	Items      []TriageSessionItemView `json:"items"`
	HasMore    bool                    `json:"has_more,omitempty"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

type TriageSessionReadOptions struct {
	BucketKey        string
	Cursor           string
	Limit            int
	CompactIssues    bool
	MaxResponseBytes int
}

type TriageSessionListResponse struct {
	Sessions []corestore.TriageSession `json:"sessions"`
}

type TriageSessionItemView struct {
	corestore.TriageSessionItem
	LeftBacklog bool                `json:"left_backlog,omitempty"`
	Issue       *TriageIssueSummary `json:"issue,omitempty"`
}

type TriageIssueSummary struct {
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	Number     int                      `json:"number"`
	Identifier string                   `json:"identifier"`
	Title      string                   `json:"title"`
	Body       string                   `json:"body,omitempty"`
	State      string                   `json:"state"`
	Priority   *int                     `json:"priority,omitempty"`
	Labels     []string                 `json:"labels"`
	Assignees  []string                 `json:"assignees"`
	Revision   tracker.Revision         `json:"revision,string"`
	CreatedAt  time.Time                `json:"created_at"`
	UpdatedAt  time.Time                `json:"updated_at"`
}

type TriageCreateRequest struct {
	RequestID     string `json:"request_id"`
	Title         string `json:"title,omitempty"`
	SourceKind    string `json:"source_kind,omitempty"`
	ManualGroupBy string `json:"manual_group_by,omitempty"`
	LunaScope     string `json:"luna_scope,omitempty"`
	LunaLimit     int    `json:"luna_limit,omitempty"`
	LunaFocus     string `json:"luna_focus,omitempty"`
}

type TriageUpdateRequest struct {
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
}

type TriageUpsertItemInput struct {
	WorkItemID        string `json:"work_item_id"`
	BucketKey         string `json:"bucket_key"`
	BucketLabel       string `json:"bucket_label"`
	BucketOrder       int    `json:"bucket_order,omitempty"`
	ItemOrder         int    `json:"item_order,omitempty"`
	AISummary         string `json:"ai_summary,omitempty"`
	AIRecommendation  string `json:"ai_recommendation,omitempty"`
	AIRationale       string `json:"ai_rationale,omitempty"`
	AITargetProjectID string `json:"ai_target_project_id,omitempty"`
	StagedPriority    *int   `json:"staged_priority,omitempty"`
	StagedNote        string `json:"staged_note,omitempty"`
}

type TriageUpsertItemsRequest struct {
	RequestID string                  `json:"request_id"`
	Items     []TriageUpsertItemInput `json:"items"`
}

type TriageUpsertItemsResponse struct {
	Session        corestore.TriageSession `json:"session"`
	UpsertedCount  int                     `json:"upserted_count"`
	SkippedItemIDs []string                `json:"skipped_item_ids,omitempty"`
}

type TriageStageEditRequest struct {
	StagedAction          string `json:"staged_action"`
	StagedTargetProjectID string `json:"staged_target_project_id,omitempty"`
	StagedPriority        *int   `json:"staged_priority,omitempty"`
	StagedNote            string `json:"staged_note,omitempty"`
	DecisionOrigin        string `json:"decision_origin,omitempty"`
}

type TriageClearBucketRequest struct {
	BucketKey string `json:"bucket_key"`
}

type TriageApplyRequest struct {
	RequestID       string            `json:"request_id"`
	BucketKey       string            `json:"bucket_key,omitempty"`
	WorkItemIDs     []string          `json:"work_item_ids,omitempty"`
	RetryFailedOnly bool              `json:"retry_failed_only,omitempty"`
	Revisions       map[string]int64  `json:"revisions,omitempty"`
	ExpectedActions map[string]string `json:"expected_actions,omitempty"`
}

type TriageApplyItemResult struct {
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	Action     string                   `json:"action"`
	Status     string                   `json:"status"`
	Revision   tracker.Revision         `json:"revision,omitempty,string"`
	State      string                   `json:"state,omitempty"`
	Error      *ApplyItemError          `json:"error,omitempty"`
}

type TriageApplyResponse struct {
	Session        corestore.TriageSession `json:"session"`
	SucceededCount int                     `json:"succeeded_count"`
	FailedCount    int                     `json:"failed_count"`
	RemainingCount int                     `json:"remaining_count,omitempty"`
	HasMore        bool                    `json:"has_more,omitempty"`
	Results        []TriageApplyItemResult `json:"results"`
}

type TriageAnalyzeRequest struct {
	Scope string `json:"scope,omitempty"`
	Limit int    `json:"limit,omitempty"`
	Focus string `json:"focus,omitempty"`
}

type TriageAnalyzeSummaryResponse struct {
	Session       corestore.TriageSession `json:"session"`
	AnalyzedCount int                     `json:"analyzed_count"`
	UpsertedCount int                     `json:"upserted_count"`
}

func (s *Service) authorizeTriageScope(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope) error {
	if scope.Credential.HostedRole == "reporter" {
		return operatortool.ErrAccessDenied
	}
	if err := s.deps.AuthorizeNativeWorkflowScope(ctx, r, scope); err != nil {
		return err
	}
	if scope.Credential.Hosted != nil {
		member, err := r.AuthorizeAccess(ctx, s.deps.AccessAuthority(scope, true), s.deps.Clock())
		if err != nil {
			return err
		}
		if member.Role == "reporter" {
			return operatortool.ErrAccessDenied
		}
	}
	return nil
}

func (s *Service) triageReceiptReplay(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string, out any) (bool, error) {
	if s.deps.Repository() == nil || strings.TrimSpace(key) == "" {
		return false, nil
	}
	var receipt eventstore.Receipt
	var found bool
	err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var readErr error
		receipt, readErr = r.ReplayReceipt(ctx, scope.Credential.ID, operation, key)
		if errors.Is(readErr, corestore.ErrNotFound) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return false, err
	}
	if receipt.RequestHash != hash {
		return false, hubapi.NativeConflict(0)
	}
	raw, err := eventstore.NewContent(s.deps.RunDetailStore()).Receipt(ctx, receipt)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return false, operatortool.ErrServiceUnavailable
	}
	return true, nil
}

func (s *Service) storeTriageReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string, value any) error {
	if s.deps.Repository() == nil || strings.TrimSpace(key) == "" {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	now := s.deps.Clock().UTC()
	prepared, err := eventstore.NewContent(s.deps.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{
		OrganizationID:        scope.Organization,
		ActorID:               scope.Credential.ID,
		Operation:             operation,
		CommandKey:            key,
		RequestHash:           hash,
		CreatedAt:             now,
		ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano(),
	}, raw)
	if err != nil {
		return err
	}
	return s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.PutReceipt(ctx, prepared)
		return err
	})
}

func (s *Service) claimTriageReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (eventstore.Receipt, bool, error) {
	now := s.deps.Clock().UTC()
	var stored eventstore.Receipt
	var claimed bool
	err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var claimErr error
		stored, claimed, claimErr = receipts.ClaimReceipt(ctx, receiptstore.Record{
			OrganizationID:  scope.Organization,
			ActorID:         scope.Credential.ID,
			Operation:       operation,
			CommandKey:      key,
			RequestHash:     hash,
			CreatedAt:       now,
			ResponseClaimed: true,
			ResponsePending: true,
		})
		return claimErr
	})
	if errors.Is(err, corestore.ErrRevisionConflict) {
		return eventstore.Receipt{}, false, hubapi.NativeConflict(0)
	}
	if err != nil {
		return eventstore.Receipt{}, false, err
	}
	return stored, claimed, nil
}

func (s *Service) completeTriageReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return errors.Join(mutation.ErrUncertain, err)
	}
	completeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	now := s.deps.Clock().UTC()
	prepared, err := eventstore.NewContent(s.deps.RunDetailStore()).PrepareReceipt(completeCtx, eventstore.Receipt{
		OrganizationID:        scope.Organization,
		ActorID:               scope.Credential.ID,
		Operation:             operation,
		CommandKey:            key,
		RequestHash:           hash,
		CreatedAt:             now,
		ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano(),
	}, raw)
	if err != nil {
		return errors.Join(mutation.ErrUncertain, err)
	}
	if err := s.deps.Repository().WriteTenant(completeCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if err := w.LockArchiveAccounting(completeCtx); err != nil {
			return err
		}
		_, err := receipts.CompleteReceipt(completeCtx, prepared)
		return err
	}); err != nil {
		return errors.Join(mutation.ErrUncertain, err)
	}
	return nil
}

func (s *Service) abandonTriageReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	if err := s.deps.Repository().WriteTenant(cleanupCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		return receipts.AbandonReceipt(cleanupCtx, scope.Credential.ID, operation, key, hash)
	}); err != nil {
		slog.WarnContext(cleanupCtx, "abandon triage apply receipt failed", "organization_id", string(scope.Organization), "command_key", key, "error", err)
	}
}

func (s *Service) decodeTriageApplyReceipt(ctx context.Context, receipt eventstore.Receipt, hash string) (TriageApplyResponse, error) {
	if receipt.RequestHash != hash {
		return TriageApplyResponse{}, hubapi.NativeConflict(0)
	}
	raw, err := eventstore.NewContent(s.deps.RunDetailStore()).Receipt(ctx, receipt)
	if err != nil {
		return TriageApplyResponse{}, err
	}
	var replayed TriageApplyResponse
	if err := json.Unmarshal(raw, &replayed); err != nil {
		return TriageApplyResponse{}, operatortool.ErrServiceUnavailable
	}
	return replayed, nil
}

func (s *Service) Create(ctx context.Context, scope hubscope.NativeScope, req TriageCreateRequest) (TriageSessionResponse, error) {
	if s.deps.Repository() == nil {
		return TriageSessionResponse{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.Title = strings.TrimSpace(req.Title)
	req.SourceKind = strings.TrimSpace(req.SourceKind)
	req.ManualGroupBy = strings.TrimSpace(req.ManualGroupBy)
	req.LunaScope = strings.TrimSpace(req.LunaScope)
	req.LunaFocus = strings.TrimSpace(req.LunaFocus)
	if req.SourceKind == "" {
		req.SourceKind = corestore.TriageSourceLocalAI
	}
	if !validTriageSourceKind(req.SourceKind) {
		return TriageSessionResponse{}, hubapi.NativePublicInvalid("source_kind must be local_ai, luna, or manual")
	}
	if req.Title == "" {
		req.Title = "Backlog Triage"
	}
	if len(req.Title) > 256 {
		return TriageSessionResponse{}, hubapi.NativePublicInvalid("title must be at most 256 bytes")
	}
	if len(req.LunaFocus) > 1024 {
		return TriageSessionResponse{}, hubapi.NativePublicInvalid("luna_focus must be at most 1024 bytes")
	}

	op := workspacehub.NativeOperation(scope, http.MethodPost, "/triage-sessions")
	hash, err := hubapi.CommandHash(req)
	if err != nil {
		return TriageSessionResponse{}, operatortool.ErrInvalidArguments
	}
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		return s.authorizeTriageScope(ctx, r, scope)
	}); err != nil {
		return TriageSessionResponse{}, err
	}
	var replayed TriageSessionResponse
	if ok, replayErr := s.triageReceiptReplay(ctx, scope, op, req.RequestID, hash, &replayed); replayErr != nil {
		return TriageSessionResponse{}, replayErr
	} else if ok {
		return s.Get(ctx, scope, replayed.Session.ID)
	}

	now := s.deps.Clock().UTC()
	initialStatus := corestore.TriageStatusWaiting
	if req.SourceKind == corestore.TriageSourceManual {
		initialStatus = corestore.TriageStatusActive
	}
	created := corestore.TriageSession{
		OrganizationID:       scope.Organization,
		ProjectID:            scope.Project,
		ID:                   hubapi.NewID("ts"),
		Title:                req.Title,
		SourceKind:           req.SourceKind,
		Status:               initialStatus,
		CreatedByPrincipalID: scope.Actor().PrincipalID,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	var preparedReceipt eventstore.Receipt
	if req.RequestID != "" {
		rawReceipt, marshalErr := json.Marshal(TriageSessionResponse{Session: created, Items: []TriageSessionItemView{}})
		if marshalErr != nil {
			return TriageSessionResponse{}, marshalErr
		}
		preparedReceipt, err = eventstore.NewContent(s.deps.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{
			OrganizationID:        scope.Organization,
			ActorID:               scope.Credential.ID,
			Operation:             op,
			CommandKey:            req.RequestID,
			RequestHash:           hash,
			CreatedAt:             now,
			ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano(),
		}, rawReceipt)
		if err != nil {
			return TriageSessionResponse{}, err
		}
	}
	var racedReplay bool
	if err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if req.RequestID != "" {
			existingReceipt, receiptErr := w.ReplayReceipt(ctx, scope.Credential.ID, op, req.RequestID)
			if receiptErr == nil {
				if existingReceipt.RequestHash != hash {
					return hubapi.NativeConflict(0)
				}
				racedReplay = true
				return nil
			}
			if !errors.Is(receiptErr, corestore.ErrNotFound) {
				return receiptErr
			}
			if _, err := w.PutReceipt(ctx, preparedReceipt); err != nil {
				return err
			}
		}
		var writeErr error
		created, writeErr = tw.CreateTriageSession(ctx, created)
		return writeErr
	}); err != nil {
		return TriageSessionResponse{}, err
	}
	if racedReplay {
		if ok, replayErr := s.triageReceiptReplay(ctx, scope, op, req.RequestID, hash, &replayed); replayErr != nil {
			return TriageSessionResponse{}, replayErr
		} else if ok {
			return s.Get(ctx, scope, replayed.Session.ID)
		}
	}

	switch req.SourceKind {
	case corestore.TriageSourceManual:
		if err := s.populateManualTriageSession(ctx, scope, created.ID, req.ManualGroupBy); err != nil {
			return TriageSessionResponse{}, err
		}
	case corestore.TriageSourceLuna:
		if _, err := s.AnalyzeWithLuna(ctx, scope, created.ID, TriageAnalyzeRequest{
			Scope: req.LunaScope,
			Limit: req.LunaLimit,
			Focus: req.LunaFocus,
		}); err != nil {
			return TriageSessionResponse{}, err
		}
	}

	return s.Get(ctx, scope, created.ID)
}

func (s *Service) List(ctx context.Context, scope hubscope.NativeScope, status string, limit int) (TriageSessionListResponse, error) {
	if s.deps.Repository() == nil {
		return TriageSessionListResponse{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	status = strings.TrimSpace(status)
	if status != "" && !validTriageStatus(status) {
		return TriageSessionListResponse{}, hubapi.NativePublicInvalid("status must be waiting, active, completed, or archived")
	}
	if limit <= 0 || limit > corestore.TriageSessionListLimit {
		limit = corestore.TriageSessionListLimit
	}
	var sessions []corestore.TriageSession
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeTriageScope(ctx, r, scope); err != nil {
			return err
		}
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var readErr error
		sessions, readErr = tr.ListTriageSessions(ctx, scope.Project, status, limit)
		return readErr
	}); err != nil {
		return TriageSessionListResponse{}, err
	}
	if sessions == nil {
		sessions = []corestore.TriageSession{}
	}
	return TriageSessionListResponse{Sessions: sessions}, nil
}

func (s *Service) Get(ctx context.Context, scope hubscope.NativeScope, sessionID string) (TriageSessionResponse, error) {
	return s.GetPage(ctx, scope, sessionID, TriageSessionReadOptions{})
}

func (s *Service) GetPage(ctx context.Context, scope hubscope.NativeScope, sessionID string, opts TriageSessionReadOptions) (TriageSessionResponse, error) {
	if s.deps.Repository() == nil {
		return TriageSessionResponse{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return TriageSessionResponse{}, hubapi.NativePublicInvalid("session_id is required")
	}
	bucketKey := strings.TrimSpace(opts.BucketKey)
	var after *corestore.TriageSessionItemCursor
	if strings.TrimSpace(opts.Cursor) != "" {
		decoded, err := decodeTriageItemCursor(opts.Cursor)
		if err != nil {
			return TriageSessionResponse{}, err
		}
		after = &decoded
	}
	pageLimit := opts.Limit
	if pageLimit > corestore.TriageSessionMaxItems {
		pageLimit = corestore.TriageSessionMaxItems
	}
	type itemRecordPair struct {
		row     corestore.WorkItem
		version eventstore.CollaborationVersion
	}
	var session corestore.TriageSession
	var rawItems []corestore.TriageSessionItem
	var pairs []itemRecordPair
	var hasMore bool
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeTriageScope(ctx, r, scope); err != nil {
			return err
		}
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		session, err = tr.GetTriageSession(ctx, scope.Project, sessionID)
		if err != nil {
			return err
		}
		if pageLimit > 0 || bucketKey != "" || after != nil {
			queryLimit := corestore.TriageSessionMaxItems
			if pageLimit > 0 {
				queryLimit = pageLimit + 1
			}
			rawItems, err = tr.ListTriageSessionItemsPage(ctx, scope.Project, sessionID, corestore.TriageSessionItemPageFilter{
				BucketKey: bucketKey,
				After:     after,
				Limit:     queryLimit,
			})
		} else {
			rawItems, err = tr.ListTriageSessionItems(ctx, scope.Project, sessionID, corestore.TriageSessionMaxItems)
		}
		if err != nil {
			return err
		}
		if pageLimit > 0 && len(rawItems) > pageLimit {
			hasMore = true
			rawItems = rawItems[:pageLimit]
		}
		if len(rawItems) == 0 {
			return nil
		}
		pairs = make([]itemRecordPair, 0, len(rawItems))
		for _, item := range rawItems {
			row, rowErr := r.WorkItem(ctx, scope.Project, item.WorkItemID)
			if rowErr != nil {
				continue
			}
			version, verErr := r.CollaborationVersion(ctx, string(row.NativeID), row.Revision)
			if verErr != nil {
				continue
			}
			pairs = append(pairs, itemRecordPair{row: row, version: version})
		}
		return nil
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageSessionResponse{}, hubapi.NativeNotFound()
		}
		return TriageSessionResponse{}, err
	}

	// Hydrate object-store bodies outside the PostgreSQL transaction (INV-21).
	issueMap := make(map[tracker.NativeWorkItemID]TriageIssueSummary, len(pairs))
	leftBacklog := make(map[tracker.NativeWorkItemID]bool, len(pairs))
	for _, pair := range pairs {
		leftBacklog[pair.row.NativeID] = pair.row.WorkflowStateName != nil && *pair.row.WorkflowStateName != "Backlog"
		issue, hydErr := s.deps.HydrateCanonicalWorkItem(ctx, pair.row, pair.version)
		if hydErr != nil {
			continue
		}
		summary := triageIssueSummaryFromNative(issue)
		if opts.CompactIssues {
			summary.Body = ""
		}
		issueMap[pair.row.NativeID] = summary
	}

	items := make([]TriageSessionItemView, 0, len(rawItems))
	for _, item := range rawItems {
		view := TriageSessionItemView{TriageSessionItem: item, LeftBacklog: item.AppliedAt == nil && leftBacklog[item.WorkItemID]}
		if summary, ok := issueMap[item.WorkItemID]; ok {
			copySummary := summary
			view.Issue = &copySummary
		}
		items = append(items, view)
	}

	if opts.MaxResponseBytes > 0 && len(items) > 0 {
		items, hasMore = fitTriageSessionItemsToBudget(session, items, hasMore, opts.MaxResponseBytes)
	}

	var nextCursor string
	if hasMore && len(items) > 0 {
		var err error
		nextCursor, err = encodeTriageItemCursor(items[len(items)-1].TriageSessionItem)
		if err != nil {
			return TriageSessionResponse{}, err
		}
	}
	return TriageSessionResponse{
		Session:    session,
		Items:      items,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

func fitTriageSessionItemsToBudget(session corestore.TriageSession, items []TriageSessionItemView, hasMore bool, maxBytes int) ([]TriageSessionItemView, bool) {
	envelopeRaw, err := json.Marshal(TriageSessionResponse{
		Session:    session,
		Items:      []TriageSessionItemView{},
		HasMore:    true,
		NextCursor: strings.Repeat("x", 1024),
	})
	if err != nil {
		return items, hasMore
	}
	used := len(envelopeRaw)
	bounded := make([]TriageSessionItemView, 0, len(items))
	for _, item := range items {
		raw, marshalErr := json.Marshal(item)
		if marshalErr != nil {
			continue
		}
		if len(bounded) > 0 && used+len(raw)+1 > maxBytes {
			return bounded, true
		}
		used += len(raw) + 1
		bounded = append(bounded, item)
	}
	return bounded, hasMore
}

const triageItemCursorVersion = 1

func encodeTriageItemCursor(item corestore.TriageSessionItem) (string, error) {
	bucketKey := item.BucketKey
	workItemID := string(item.WorkItemID)
	buf := make([]byte, 0, 1+4*binary.MaxVarintLen64+len(bucketKey)+len(workItemID))
	buf = append(buf, triageItemCursorVersion)
	buf = binary.AppendVarint(buf, int64(item.BucketOrder))
	buf = binary.AppendVarint(buf, int64(item.ItemOrder))
	buf = binary.AppendUvarint(buf, uint64(len(bucketKey)))
	buf = append(buf, bucketKey...)
	buf = binary.AppendUvarint(buf, uint64(len(workItemID)))
	buf = append(buf, workItemID...)
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func decodeTriageItemCursor(cursor string) (corestore.TriageSessionItemCursor, error) {
	cursor = strings.TrimSpace(cursor)
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(raw) == 0 || raw[0] != triageItemCursorVersion {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	rest := raw[1:]
	bucketOrder, n := binary.Varint(rest)
	if n <= 0 || bucketOrder < math.MinInt || bucketOrder > math.MaxInt {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	rest = rest[n:]
	itemOrder, n := binary.Varint(rest)
	if n <= 0 || itemOrder < math.MinInt || itemOrder > math.MaxInt {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	rest = rest[n:]
	bucketKeyLen, n := binary.Uvarint(rest)
	if n <= 0 || bucketKeyLen > uint64(len(rest)-n) {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	rest = rest[n:]
	bucketKey := string(rest[:bucketKeyLen])
	rest = rest[bucketKeyLen:]
	workItemIDLen, n := binary.Uvarint(rest)
	if n <= 0 || workItemIDLen > uint64(len(rest)-n) {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	rest = rest[n:]
	workItemID := string(rest[:workItemIDLen])
	rest = rest[workItemIDLen:]
	if len(rest) != 0 || !utf8.ValidString(bucketKey) || !utf8.ValidString(workItemID) {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	if strings.TrimSpace(bucketKey) == "" || strings.TrimSpace(workItemID) == "" {
		return corestore.TriageSessionItemCursor{}, hubapi.NativePublicInvalid("cursor is invalid")
	}
	return corestore.TriageSessionItemCursor{
		BucketOrder: int(bucketOrder),
		BucketKey:   bucketKey,
		ItemOrder:   int(itemOrder),
		WorkItemID:  tracker.NativeWorkItemID(workItemID),
	}, nil
}

func triageIssueSummaryFromNative(issue tracker.NativeIssue) TriageIssueSummary {
	labels := issue.Labels
	if labels == nil {
		labels = []string{}
	}
	assignees := issue.Assignees
	if assignees == nil {
		assignees = []string{}
	}
	return TriageIssueSummary{
		WorkItemID: issue.WorkItemID,
		Number:     issue.Number,
		Identifier: fmt.Sprintf("%s#%d", issue.ProjectID, issue.Number),
		Title:      issue.Title,
		Body:       issue.Body,
		State:      issue.State,
		Priority:   issue.Priority,
		Labels:     labels,
		Assignees:  assignees,
		Revision:   issue.Revision,
		CreatedAt:  issue.CreatedAt.UTC(),
		UpdatedAt:  issue.UpdatedAt.UTC(),
	}
}

func (s *Service) GetSummary(ctx context.Context, scope hubscope.NativeScope, sessionID string) (corestore.TriageSession, error) {
	if s.deps.Repository() == nil {
		return corestore.TriageSession{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return corestore.TriageSession{}, hubapi.NativePublicInvalid("session_id is required")
	}
	var session corestore.TriageSession
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeTriageScope(ctx, r, scope); err != nil {
			return err
		}
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		session, err = tr.GetTriageSessionSummary(ctx, scope.Project, sessionID)
		return err
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return corestore.TriageSession{}, hubapi.NativeNotFound()
		}
		return corestore.TriageSession{}, err
	}
	return session, nil
}

func (s *Service) Update(ctx context.Context, scope hubscope.NativeScope, sessionID string, req TriageUpdateRequest) (corestore.TriageSession, error) {
	if s.deps.Repository() == nil {
		return corestore.TriageSession{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Status = strings.TrimSpace(req.Status)
	if req.Title == "" && req.Status == "" {
		return corestore.TriageSession{}, hubapi.NativePublicInvalid("title or status is required")
	}
	if len(req.Title) > 256 {
		return corestore.TriageSession{}, hubapi.NativePublicInvalid("title must be at most 256 bytes")
	}
	if req.Status != "" && !validTriageStatus(req.Status) {
		return corestore.TriageSession{}, hubapi.NativePublicInvalid("status must be waiting, active, completed, or archived")
	}
	var updated corestore.TriageSession
	if err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		updated, err = tw.UpdateTriageSession(ctx, scope.Project, sessionID, req.Title, req.Status, s.deps.Clock().UTC())
		return err
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return corestore.TriageSession{}, hubapi.NativeNotFound()
		}
		return corestore.TriageSession{}, err
	}
	return updated, nil
}

func (s *Service) UpsertItems(ctx context.Context, scope hubscope.NativeScope, sessionID string, req TriageUpsertItemsRequest) (TriageUpsertItemsResponse, error) {
	if s.deps.Repository() == nil {
		return TriageUpsertItemsResponse{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	sessionID = strings.TrimSpace(sessionID)
	req.RequestID = strings.TrimSpace(req.RequestID)
	if sessionID == "" {
		return TriageUpsertItemsResponse{}, hubapi.NativePublicInvalid("session_id is required")
	}
	if len(req.Items) == 0 || len(req.Items) > corestore.TriageUpsertBatchMax {
		return TriageUpsertItemsResponse{}, hubapi.NativePublicInvalid(fmt.Sprintf("items must contain between 1 and %d entries", corestore.TriageUpsertBatchMax))
	}

	op := workspacehub.NativeOperation(scope, http.MethodPost, "/triage-sessions/"+sessionID+"/items")
	hash, err := hubapi.CommandHash(req)
	if err != nil {
		return TriageUpsertItemsResponse{}, operatortool.ErrInvalidArguments
	}
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		return s.authorizeTriageScope(ctx, r, scope)
	}); err != nil {
		return TriageUpsertItemsResponse{}, err
	}
	var replayed TriageUpsertItemsResponse
	if ok, replayErr := s.triageReceiptReplay(ctx, scope, op, req.RequestID, hash, &replayed); replayErr != nil {
		return TriageUpsertItemsResponse{}, replayErr
	} else if ok {
		return replayed, nil
	}

	resolvedItems := make([]corestore.TriageSessionItem, 0, len(req.Items))
	now := s.deps.Clock().UTC()
	for i, input := range req.Items {
		item, err := s.normalizeTriageUpsertInput(ctx, scope, sessionID, input, i, now)
		if err != nil {
			return TriageUpsertItemsResponse{}, err
		}
		resolvedItems = append(resolvedItems, item)
	}

	if err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if err := tw.LockTriageSession(ctx, scope.Project, sessionID); err != nil {
			return err
		}
		existingCount, err := tw.CountTriageSessionItems(ctx, scope.Project, sessionID)
		if err != nil {
			return err
		}
		if existingCount+len(resolvedItems) > corestore.TriageSessionMaxItems {
			// Check exact new items only if near the cap.
			existing, listErr := tw.ListTriageSessionItems(ctx, scope.Project, sessionID, corestore.TriageSessionMaxItems)
			if listErr != nil {
				return listErr
			}
			present := make(map[tracker.NativeWorkItemID]struct{}, len(existing))
			for _, ex := range existing {
				present[ex.WorkItemID] = struct{}{}
			}
			added := 0
			for _, candidate := range resolvedItems {
				if _, ok := present[candidate.WorkItemID]; !ok {
					added++
				}
			}
			if existingCount+added > corestore.TriageSessionMaxItems {
				return hubapi.NativePublicInvalid(fmt.Sprintf("session cannot exceed %d items", corestore.TriageSessionMaxItems))
			}
		}
		for _, item := range resolvedItems {
			if _, err := tw.UpsertTriageSessionItemAI(ctx, item); err != nil {
				return err
			}
		}
		return tw.TouchTriageSessionOnUpsert(ctx, scope.Project, sessionID, now)
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageUpsertItemsResponse{}, hubapi.NativeNotFound()
		}
		return TriageUpsertItemsResponse{}, err
	}

	var session corestore.TriageSession
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var readErr error
		session, readErr = tr.GetTriageSession(ctx, scope.Project, sessionID)
		return readErr
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageUpsertItemsResponse{}, hubapi.NativeNotFound()
		}
		return TriageUpsertItemsResponse{}, err
	}
	resp := TriageUpsertItemsResponse{
		Session:       session,
		UpsertedCount: len(resolvedItems),
	}
	if err := s.storeTriageReceipt(ctx, scope, op, req.RequestID, hash, resp); err != nil {
		return TriageUpsertItemsResponse{}, err
	}
	return resp, nil
}

func (s *Service) normalizeTriageUpsertInput(ctx context.Context, scope hubscope.NativeScope, sessionID string, input TriageUpsertItemInput, fallbackOrder int, now time.Time) (corestore.TriageSessionItem, error) {
	input.WorkItemID = strings.TrimSpace(input.WorkItemID)
	input.BucketKey = strings.TrimSpace(input.BucketKey)
	input.BucketLabel = strings.TrimSpace(input.BucketLabel)
	input.AISummary = strings.TrimSpace(input.AISummary)
	input.AIRecommendation = strings.TrimSpace(input.AIRecommendation)
	input.AIRationale = strings.TrimSpace(input.AIRationale)
	input.AITargetProjectID = strings.TrimSpace(input.AITargetProjectID)
	input.StagedNote = strings.TrimSpace(input.StagedNote)

	if input.WorkItemID == "" || input.BucketKey == "" || input.BucketLabel == "" {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("work_item_id, bucket_key, and bucket_label are required")
	}
	if len(input.BucketKey) > 128 || len(input.BucketLabel) > 256 || len(input.AISummary) > 2048 || len(input.AIRationale) > 2048 || len(input.StagedNote) > 2048 {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("triage item field exceeds maximum length")
	}
	if input.AIRecommendation == "" {
		input.AIRecommendation = corestore.TriageActionNone
	}
	if !validTriageAction(input.AIRecommendation) {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("ai_recommendation must be todo, backlog, cancel, transfer, or none")
	}
	if input.AIRecommendation == corestore.TriageActionTransfer && input.AITargetProjectID == "" {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("ai_target_project_id is required when ai_recommendation is transfer")
	}
	if input.StagedPriority != nil && (*input.StagedPriority < 0 || *input.StagedPriority > 3) {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("staged_priority must be between 0 and 3")
	}

	resolved, err := s.deps.ResolveOperatorNativeItem(ctx, nil, scope, input.WorkItemID)
	if err != nil {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("work_item_id not found in project")
	}

	origin := corestore.TriageOriginNone
	if input.AIRecommendation != corestore.TriageActionNone {
		origin = corestore.TriageOriginAIProposed
	}
	itemOrder := input.ItemOrder
	if itemOrder == 0 && fallbackOrder > 0 {
		itemOrder = fallbackOrder
	}
	return corestore.TriageSessionItem{
		OrganizationID:        scope.Organization,
		ProjectID:             scope.Project,
		SessionID:             sessionID,
		WorkItemID:            resolved.WorkItemID,
		BucketKey:             input.BucketKey,
		BucketLabel:           input.BucketLabel,
		BucketOrder:           input.BucketOrder,
		ItemOrder:             itemOrder,
		AISummary:             input.AISummary,
		AIRecommendation:      input.AIRecommendation,
		AIRationale:           input.AIRationale,
		AITargetProjectID:     input.AITargetProjectID,
		StagedAction:          input.AIRecommendation,
		StagedTargetProjectID: input.AITargetProjectID,
		StagedPriority:        input.StagedPriority,
		StagedNote:            input.StagedNote,
		DecisionOrigin:        origin,
		UpdatedAt:             now,
	}, nil
}

func (s *Service) UpdateItemStage(ctx context.Context, scope hubscope.NativeScope, sessionID, workItemID string, req TriageStageEditRequest) (corestore.TriageSessionItem, error) {
	if s.deps.Repository() == nil {
		return corestore.TriageSessionItem{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	req.StagedAction = strings.TrimSpace(req.StagedAction)
	req.StagedTargetProjectID = strings.TrimSpace(req.StagedTargetProjectID)
	req.StagedNote = strings.TrimSpace(req.StagedNote)
	req.DecisionOrigin = strings.TrimSpace(req.DecisionOrigin)
	if req.StagedAction == "" {
		req.StagedAction = corestore.TriageActionNone
	}
	if !validTriageAction(req.StagedAction) {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("staged_action must be todo, backlog, cancel, transfer, or none")
	}
	if req.StagedAction == corestore.TriageActionTransfer && req.StagedTargetProjectID == "" {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("staged_target_project_id is required when staged_action is transfer")
	}
	if req.StagedPriority != nil && (*req.StagedPriority < 0 || *req.StagedPriority > 3) {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("staged_priority must be between 0 and 3")
	}
	if len(req.StagedNote) > 2048 || len(req.StagedTargetProjectID) > 256 {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("staged field exceeds maximum length")
	}
	if req.DecisionOrigin == "" {
		if req.StagedAction == corestore.TriageActionNone && req.StagedPriority == nil && req.StagedNote == "" {
			req.DecisionOrigin = corestore.TriageOriginNone
		} else {
			req.DecisionOrigin = corestore.TriageOriginUserEdited
		}
	}
	if !validTriageOrigin(req.DecisionOrigin) {
		return corestore.TriageSessionItem{}, hubapi.NativePublicInvalid("decision_origin must be ai_proposed, user_edited, or none")
	}

	var updated corestore.TriageSessionItem
	now := s.deps.Clock().UTC()
	if err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		updated, err = tw.UpdateTriageSessionItemStage(ctx, corestore.TriageSessionItem{
			OrganizationID:        scope.Organization,
			ProjectID:             scope.Project,
			SessionID:             sessionID,
			WorkItemID:            tracker.NativeWorkItemID(workItemID),
			StagedAction:          req.StagedAction,
			StagedTargetProjectID: req.StagedTargetProjectID,
			StagedPriority:        req.StagedPriority,
			StagedNote:            req.StagedNote,
			DecisionOrigin:        req.DecisionOrigin,
			UpdatedAt:             now,
		})
		return err
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return corestore.TriageSessionItem{}, hubapi.NativeNotFound()
		}
		return corestore.TriageSessionItem{}, err
	}
	return updated, nil
}

func (s *Service) ClearBucket(ctx context.Context, scope hubscope.NativeScope, sessionID, bucketKey string) error {
	if s.deps.Repository() == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	bucketKey = strings.TrimSpace(bucketKey)
	if bucketKey == "" {
		return hubapi.NativePublicInvalid("bucket_key is required")
	}
	now := s.deps.Clock().UTC()
	return s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := tw.GetTriageSession(ctx, scope.Project, sessionID); err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return hubapi.NativeNotFound()
			}
			return err
		}
		return tw.ClearTriageBucketMarks(ctx, scope.Project, sessionID, bucketKey, now)
	})
}

func (s *Service) Apply(ctx context.Context, scope hubscope.NativeScope, sessionID string, req TriageApplyRequest) (TriageApplyResponse, error) {
	if s.deps.Repository() == nil {
		return TriageApplyResponse{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return TriageApplyResponse{}, hubapi.NativePublicInvalid("session_id is required")
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.BucketKey = strings.TrimSpace(req.BucketKey)
	if len(req.WorkItemIDs) > corestore.TriageApplyBatchMax {
		return TriageApplyResponse{}, &hubapi.NativeError{
			Code:          "invalid_request",
			Message:       fmt.Sprintf("work_item_ids must contain at most %d entries per request", corestore.TriageApplyBatchMax),
			Status:        http.StatusBadRequest,
			PublicMessage: true,
		}
	}

	clientRequestID := req.RequestID
	op := workspacehub.NativeOperation(scope, http.MethodPost, "/triage-sessions/"+sessionID+"/apply")
	var hash string
	if clientRequestID != "" {
		var err error
		hash, err = hubapi.CommandHash(req)
		if err != nil {
			return TriageApplyResponse{}, operatortool.ErrInvalidArguments
		}
	} else {
		req.RequestID = hubapi.NewID("triage_apply")
	}

	filterIDs := make([]string, 0, len(req.WorkItemIDs))
	for _, id := range req.WorkItemIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			filterIDs = append(filterIDs, trimmed)
		}
	}

	var session corestore.TriageSession
	var rawCandidates []corestore.TriageApplyCandidate
	var totalMatching int
	var existingReceipt eventstore.Receipt
	var foundReceipt bool
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeTriageScope(ctx, r, scope); err != nil {
			return err
		}
		if clientRequestID != "" {
			receipt, readErr := r.ReplayReceipt(ctx, scope.Credential.ID, op, clientRequestID)
			if readErr == nil {
				existingReceipt = receipt
				foundReceipt = true
				return nil
			}
			if !errors.Is(readErr, corestore.ErrNotFound) {
				return readErr
			}
		}
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		session, err = tr.GetTriageSession(ctx, scope.Project, sessionID)
		if err != nil {
			return err
		}
		if session.Status == corestore.TriageStatusArchived {
			return hubapi.NativePublicInvalid("Cannot apply an archived triage session")
		}
		if len(req.WorkItemIDs) > 0 && len(filterIDs) == 0 {
			return nil
		}
		rawCandidates, totalMatching, err = tr.ListTriageApplyCandidates(ctx, scope.Project, sessionID, corestore.TriageApplyCandidateFilter{
			BucketKey:       req.BucketKey,
			WorkItemIDs:     filterIDs,
			RetryFailedOnly: req.RetryFailedOnly,
			Limit:           corestore.TriageApplyBatchMax,
		})
		return err
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageApplyResponse{}, hubapi.NativeNotFound()
		}
		return TriageApplyResponse{}, err
	}
	if foundReceipt {
		return s.decodeTriageApplyReceipt(ctx, existingReceipt, hash)
	}

	if clientRequestID != "" {
		stored, claimed, claimErr := s.claimTriageReceipt(ctx, scope, op, clientRequestID, hash)
		if claimErr != nil {
			return TriageApplyResponse{}, claimErr
		}
		if !claimed {
			return s.decodeTriageApplyReceipt(ctx, stored, hash)
		}
	}

	candidates := make([]TriageSessionItemView, 0, len(rawCandidates))
	for _, raw := range rawCandidates {
		view := TriageSessionItemView{
			TriageSessionItem: raw.Item,
		}
		if raw.HasIssue {
			view.Issue = &TriageIssueSummary{
				WorkItemID: raw.Item.WorkItemID,
				Number:     raw.IssueNumber,
				State:      raw.IssueState,
				Revision:   raw.IssueRevision,
			}
		}
		candidates = append(candidates, view)
	}

	remaining := max(0, totalMatching-len(candidates))

	results := make([]TriageApplyItemResult, 0, len(candidates))
	succeeded := 0
	failed := 0
	now := s.deps.Clock().UTC()

	for i, item := range candidates {
		if err := ctx.Err(); err != nil {
			if i == 0 && clientRequestID != "" {
				s.abandonTriageReceipt(ctx, scope, op, clientRequestID, hash)
			}
			return TriageApplyResponse{}, err
		}
		if req.ExpectedActions != nil {
			if expectedAction, ok := req.ExpectedActions[string(item.WorkItemID)]; ok && expectedAction != item.StagedAction {
				classified := &ApplyItemError{
					Code:    "decision_conflict",
					Message: "Staged action changed since review; refresh and retry",
				}
				if markErr := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
					tw, ok := w.(corestore.TriageSessionWriter)
					if !ok {
						return nil
					}
					return tw.MarkTriageSessionItemError(ctx, scope.Project, sessionID, item.WorkItemID, classified.Code, classified.Message, s.deps.Clock().UTC())
				}); markErr != nil {
					slog.WarnContext(ctx, "mark triage item conflict failed", "session_id", sessionID, "work_item_id", item.WorkItemID, "error", markErr)
				}
				results = append(results, TriageApplyItemResult{
					WorkItemID: item.WorkItemID,
					Action:     item.StagedAction,
					Status:     "error",
					Error:      classified,
				})
				failed++
				continue
			}
		}
		expectedRev := tracker.Revision(0)
		if req.Revisions != nil {
			if rev, ok := req.Revisions[string(item.WorkItemID)]; ok && rev > 0 {
				expectedRev = tracker.Revision(rev)
			}
		}
		if expectedRev == 0 && item.Issue != nil {
			expectedRev = item.Issue.Revision
		}
		itemKey := bulkItemRequestID("triage_apply", string(scope.Project), req.RequestID, i, string(item.WorkItemID))

		newRev, newState, applyErr := s.applySingleTriageItem(ctx, scope, item, expectedRev, itemKey)
		if applyErr != nil {
			classified := s.classifyTriageApplyError(applyErr)
			if markErr := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
				tw, ok := w.(corestore.TriageSessionWriter)
				if !ok {
					return nil
				}
				return tw.MarkTriageSessionItemError(ctx, scope.Project, sessionID, item.WorkItemID, classified.Code, classified.Message, s.deps.Clock().UTC())
			}); markErr != nil {
				slog.WarnContext(ctx, "mark triage item error failed", "session_id", sessionID, "work_item_id", item.WorkItemID, "error", markErr)
			}
			results = append(results, TriageApplyItemResult{
				WorkItemID: item.WorkItemID,
				Action:     item.StagedAction,
				Status:     "error",
				Error:      classified,
			})
			failed++
			continue
		}

		if markErr := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			tw, ok := w.(corestore.TriageSessionWriter)
			if !ok {
				return nil
			}
			return tw.MarkTriageSessionItemApplied(ctx, scope.Project, sessionID, item.WorkItemID, now)
		}); markErr != nil {
			slog.WarnContext(ctx, "mark triage item applied failed", "session_id", sessionID, "work_item_id", item.WorkItemID, "error", markErr)
		}
		results = append(results, TriageApplyItemResult{
			WorkItemID: item.WorkItemID,
			Action:     item.StagedAction,
			Status:     "ok",
			Revision:   newRev,
			State:      newState,
		})
		succeeded++
	}

	var updatedSession corestore.TriageSession
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		updatedSession, err = tr.GetTriageSessionSummary(ctx, scope.Project, sessionID)
		return err
	}); err != nil {
		if len(candidates) == 0 && clientRequestID != "" {
			s.abandonTriageReceipt(ctx, scope, op, clientRequestID, hash)
		}
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageApplyResponse{}, hubapi.NativeNotFound()
		}
		return TriageApplyResponse{}, err
	}
	if updatedSession.TotalItems > 0 && updatedSession.PendingItems == 0 && updatedSession.Status != corestore.TriageStatusCompleted {
		if completed, compErr := s.Update(ctx, scope, sessionID, TriageUpdateRequest{Status: corestore.TriageStatusCompleted}); compErr == nil {
			updatedSession.Status = completed.Status
			updatedSession.UpdatedAt = completed.UpdatedAt
		}
	}

	resp := TriageApplyResponse{
		Session:        updatedSession,
		SucceededCount: succeeded,
		FailedCount:    failed,
		RemainingCount: remaining,
		HasMore:        remaining > 0,
		Results:        results,
	}
	if clientRequestID != "" {
		if err := ctx.Err(); err != nil {
			if len(candidates) == 0 {
				s.abandonTriageReceipt(ctx, scope, op, clientRequestID, hash)
			}
			return TriageApplyResponse{}, err
		}
		if err := s.completeTriageReceipt(ctx, scope, op, clientRequestID, hash, resp); err != nil {
			return TriageApplyResponse{}, err
		}
	}
	return resp, nil
}

func (s *Service) applySingleTriageItem(ctx context.Context, scope hubscope.NativeScope, item TriageSessionItemView, expectedRev tracker.Revision, itemKey string) (tracker.Revision, string, error) {
	workItemID := string(item.WorkItemID)
	currentRev := expectedRev
	currentState := ""
	if item.Issue != nil {
		currentState = item.Issue.State
	}

	// Apply priority change first if staged (except on cancel).
	if item.StagedPriority != nil && item.StagedAction != corestore.TriageActionCancel && item.StagedAction != corestore.TriageActionTransfer {
		raw, err := s.deps.UpdateNativeIssue(ctx, scope, workItemID, tracker.UpdateIssue{
			Mutation:         tracker.Mutation{IdempotencyKey: itemKey + ":prio"},
			ExpectedRevision: currentRev,
			Priority:         tracker.SetPriority(item.StagedPriority),
		})
		if err != nil {
			return 0, "", err
		}
		var updated tracker.NativeIssue
		if json.Unmarshal(raw, &updated) == nil && updated.Revision > 0 {
			currentRev = updated.Revision
			currentState = updated.State
		}
	}

	switch item.StagedAction {
	case corestore.TriageActionTodo:
		raw, err := s.deps.TransitionNativeIssue(ctx, scope, workItemID, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: itemKey + ":move"},
			State:            "Todo",
			Reason:           "user_requested",
			ReasonDetail:     item.StagedNote,
			ExpectedRevision: currentRev,
		})
		if err != nil {
			return 0, "", err
		}
		var moved tracker.NativeIssue
		if json.Unmarshal(raw, &moved) == nil {
			return moved.Revision, moved.State, nil
		}
		return currentRev, "Todo", nil

	case corestore.TriageActionCancel:
		raw, err := s.deps.TransitionNativeIssue(ctx, scope, workItemID, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: itemKey + ":cancel"},
			State:            "Cancelled",
			Reason:           "user_requested",
			ReasonDetail:     item.StagedNote,
			ExpectedRevision: currentRev,
		})
		if err != nil {
			return 0, "", err
		}
		var cancelled tracker.NativeIssue
		if json.Unmarshal(raw, &cancelled) == nil {
			return cancelled.Revision, cancelled.State, nil
		}
		return currentRev, "Cancelled", nil

	case corestore.TriageActionBacklog:
		if strings.TrimSpace(item.StagedNote) != "" {
			if _, err := s.deps.CreateNativeComment(ctx, scope, workItemID, tracker.CreateComment{
				Mutation: tracker.Mutation{IdempotencyKey: itemKey + ":note"},
				Body:     item.StagedNote,
			}); err != nil {
				return 0, "", err
			}
		}
		return currentRev, currentState, nil

	case corestore.TriageActionTransfer:
		targetProject := tracker.ProjectID(strings.TrimSpace(item.StagedTargetProjectID))
		if targetProject == "" || targetProject == scope.Project {
			return 0, "", hubapi.NativePublicInvalid("target project must be a different project")
		}
		targetScope := scope
		targetScope.Project = targetProject
		if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			return s.authorizeTriageScope(ctx, r, targetScope)
		}); err != nil {
			return 0, "", err
		}
		// Always load and verify the live hydrated source issue before creating the destination
		// issue so a stale revision or hydration failure never creates a partial/orphan copy.
		liveSource, liveErr := s.deps.ReadWorkItem(ctx, scope, workItemID)
		if liveErr != nil {
			return 0, "", liveErr
		}
		if currentRev > 0 && liveSource.Revision != currentRev {
			return 0, "", hubapi.NativeConflict(liveSource.Revision)
		}
		currentRev = liveSource.Revision
		title := liveSource.Title
		body := liveSource.Body
		labels := liveSource.Labels
		assignees := liveSource.Assignees
		priority := item.StagedPriority
		if priority == nil {
			priority = liveSource.Priority
		}
		if strings.TrimSpace(item.StagedNote) != "" {
			if body != "" {
				body += "\n\n---\nTransferred note: " + item.StagedNote
			} else {
				body = "Transferred note: " + item.StagedNote
			}
		}
		var createPriority *int
		if priority != nil {
			p := *priority
			createPriority = &p
		}
		// Deterministic key per session+item ensures retries reuse the same destination issue.
		transferCreateKey := bulkItemRequestID("triage_transfer_create", string(scope.Project), item.SessionID, 0, workItemID)
		createdRaw, err := s.deps.CreateNativeIssue(ctx, targetScope, tracker.CreateIssue{
			Mutation:  tracker.Mutation{IdempotencyKey: transferCreateKey},
			Title:     title,
			Body:      body,
			State:     "Backlog",
			Labels:    labels,
			Assignees: assignees,
			Priority:  createPriority,
		})
		if err != nil {
			return 0, "", err
		}
		var createdIssue tracker.NativeIssue
		reason := fmt.Sprintf("Transferred to project %s", targetProject)
		if json.Unmarshal(createdRaw, &createdIssue) == nil && createdIssue.Number > 0 {
			reason = fmt.Sprintf("Transferred to %s#%d", targetProject, createdIssue.Number)
		}
		if strings.TrimSpace(item.StagedNote) != "" {
			reason += ": " + item.StagedNote
		}
		movedRaw, err := s.deps.TransitionNativeIssue(ctx, scope, workItemID, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: itemKey + ":transfer_cancel"},
			State:            "Cancelled",
			Reason:           "user_requested",
			ReasonDetail:     reason,
			ExpectedRevision: currentRev,
		})
		if err != nil {
			return 0, "", err
		}
		var moved tracker.NativeIssue
		if json.Unmarshal(movedRaw, &moved) == nil {
			return moved.Revision, moved.State, nil
		}
		return currentRev, "Cancelled", nil

	default:
		return currentRev, currentState, nil
	}
}

func (s *Service) populateManualTriageSession(ctx context.Context, scope hubscope.NativeScope, sessionID, groupBy string) error {
	groupBy = strings.ToLower(strings.TrimSpace(groupBy))
	if groupBy == "" {
		groupBy = "priority"
	}
	issues, err := s.loadBacklogSlice(ctx, scope, "all", corestore.TriageSessionMaxItems)
	if err != nil {
		return err
	}
	if len(issues) == 0 {
		return nil
	}
	now := s.deps.Clock().UTC()
	items := make([]corestore.TriageSessionItem, 0, len(issues))
	for i, issue := range issues {
		bKey, bLabel, bOrder := manualBucketForIssue(issue, groupBy, now)
		items = append(items, corestore.TriageSessionItem{
			OrganizationID:   scope.Organization,
			ProjectID:        scope.Project,
			SessionID:        sessionID,
			WorkItemID:       issue.WorkItemID,
			BucketKey:        bKey,
			BucketLabel:      bLabel,
			BucketOrder:      bOrder,
			ItemOrder:        i,
			AIRecommendation: corestore.TriageActionNone,
			StagedAction:     corestore.TriageActionNone,
			DecisionOrigin:   corestore.TriageOriginNone,
			UpdatedAt:        now,
		})
	}
	return s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		for _, item := range items {
			if _, err := tw.UpsertTriageSessionItemAI(ctx, item); err != nil {
				return err
			}
		}
		return tw.TouchTriageSessionOnUpsert(ctx, scope.Project, sessionID, now)
	})
}

func manualBucketForIssue(issue TriageIssueSummary, groupBy string, now time.Time) (string, string, int) {
	switch groupBy {
	case "label":
		if len(issue.Labels) > 0 {
			label := strings.TrimSpace(issue.Labels[0])
			if label != "" {
				return "label:" + strings.ToLower(label), label, 0
			}
		}
		return "label:unlabeled", "Unlabeled", 99
	case "age":
		age := now.Sub(issue.CreatedAt)
		switch {
		case age < 7*24*time.Hour:
			return "age:recent", "Last 7 days", 0
		case age < 30*24*time.Hour:
			return "age:month", "8–30 days", 1
		case age < 90*24*time.Hour:
			return "age:quarter", "31–90 days", 2
		default:
			return "age:stale", "90+ days", 3
		}
	default:
		if issue.Priority == nil {
			return "priority:none", "No Priority", 4
		}
		switch *issue.Priority {
		case 0:
			return "priority:p0", "P0 · Urgent", 0
		case 1:
			return "priority:p1", "P1 · High", 1
		case 2:
			return "priority:p2", "P2 · Normal", 2
		case 3:
			return "priority:p3", "P3 · Low", 3
		default:
			return "priority:none", "No Priority", 4
		}
	}
}

func (s *Service) loadBacklogSlice(ctx context.Context, scope hubscope.NativeScope, scopeFilter string, limit int) ([]TriageIssueSummary, error) {
	if limit <= 0 || limit > corestore.TriageSessionMaxItems {
		limit = corestore.TriageLunaSliceMax
	}
	onlyHighPriority := scopeFilter == "p0_p1"
	sortMode := "priority"
	if scopeFilter == "oldest" || scopeFilter == "newest" {
		sortMode = scopeFilter
	}
	type backlogPair struct {
		row     corestore.WorkItem
		version eventstore.CollaborationVersion
	}
	var pairs []backlogPair
	if err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeTriageScope(ctx, r, scope); err != nil {
			return err
		}
		tr, ok := r.(corestore.TriageSessionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		ids, err := tr.ListBacklogWorkItemIDsForTriage(ctx, scope.Project, onlyHighPriority, sortMode, limit)
		if err != nil {
			return err
		}
		pairs = make([]backlogPair, 0, len(ids))
		for _, id := range ids {
			row, rowErr := r.WorkItem(ctx, scope.Project, id)
			if rowErr != nil {
				continue
			}
			version, verErr := r.CollaborationVersion(ctx, string(row.NativeID), row.Revision)
			if verErr != nil {
				continue
			}
			pairs = append(pairs, backlogPair{row: row, version: version})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Hydrate object-store bodies outside the PostgreSQL transaction (INV-21).
	all := make([]TriageIssueSummary, 0, len(pairs))
	for _, pair := range pairs {
		issue, hydErr := s.deps.HydrateCanonicalWorkItem(ctx, pair.row, pair.version)
		if hydErr != nil {
			continue
		}
		all = append(all, triageIssueSummaryFromNative(issue))
	}
	return all, nil
}

type LunaTriageProposal struct {
	WorkItemID        string `json:"work_item_id"`
	BucketKey         string `json:"bucket_key"`
	BucketLabel       string `json:"bucket_label"`
	AISummary         string `json:"ai_summary"`
	AIRecommendation  string `json:"ai_recommendation"`
	AIRationale       string `json:"ai_rationale"`
	AITargetProjectID string `json:"ai_target_project_id,omitempty"`
	StagedPriority    *int   `json:"staged_priority,omitempty"`
}

func (s *Service) AnalyzeWithLuna(ctx context.Context, scope hubscope.NativeScope, sessionID string, req TriageAnalyzeRequest) (TriageSessionResponse, error) {
	if _, err := s.AnalyzeWithLunaSummary(ctx, scope, sessionID, req); err != nil {
		return TriageSessionResponse{}, err
	}
	return s.Get(ctx, scope, sessionID)
}

func (s *Service) AnalyzeWithLunaSummary(ctx context.Context, scope hubscope.NativeScope, sessionID string, req TriageAnalyzeRequest) (TriageAnalyzeSummaryResponse, error) {
	session, err := s.GetSummary(ctx, scope, sessionID)
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, err
	}
	backend, model, err := s.deps.LunaBackend()
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 || limit > corestore.TriageLunaSliceMax {
		limit = 25
	}
	scopeFilter := strings.ToLower(strings.TrimSpace(req.Scope))
	if scopeFilter == "" {
		scopeFilter = "all"
	}
	issues, err := s.loadBacklogSlice(ctx, scope, scopeFilter, limit)
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, err
	}
	if len(issues) == 0 {
		return TriageAnalyzeSummaryResponse{
			Session:       session,
			AnalyzedCount: 0,
			UpsertedCount: 0,
		}, nil
	}

	// Build compact prompt without holding any DB transaction or lock (INV-21).
	var prompt strings.Builder
	prompt.WriteString("You are Luna, Detent's backlog triage assistant. Categorize these Backlog issues into 2-5 concise buckets and propose an action for each.\n")
	if focus := strings.TrimSpace(req.Focus); focus != "" {
		prompt.WriteString("Operator focus instruction: ")
		prompt.WriteString(focus)
		prompt.WriteString("\n")
	}
	prompt.WriteString("Respond ONLY with a JSON array of objects with fields: work_item_id, bucket_key (slug), bucket_label, ai_summary (<=180 chars), ai_recommendation (todo|backlog|cancel|none), ai_rationale (<=240 chars), staged_priority (optional integer 0-3).\nIssues:\n")
	allowed := make(map[tracker.NativeWorkItemID]struct{}, len(issues))
	for _, issue := range issues {
		allowed[issue.WorkItemID] = struct{}{}
		bodyPreview := issue.Body
		if len(bodyPreview) > 400 {
			bodyPreview = bodyPreview[:400]
		}
		prio := "none"
		if issue.Priority != nil {
			prio = "P" + strconv.Itoa(*issue.Priority)
		}
		fmt.Fprintf(&prompt, "- id=%s number=#%d priority=%s labels=%v title=%q body=%q\n",
			issue.WorkItemID, issue.Number, prio, issue.Labels, issue.Title, bodyPreview)
	}

	var output strings.Builder
	_, err = backend.RunTurn(ctx, runner.AgentTurnRequest{
		Prompt:          prompt.String(),
		Model:           model,
		ReasoningEffort: "low",
		TextOnly:        true,
	}, func(update runner.AgentUpdate) error {
		if update.Type == runner.AgentUpdateMessageDelta {
			output.WriteString(update.Delta)
		}
		return nil
	})
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, &hubapi.NativeError{Code: "luna_failed", Message: "Luna analysis failed", Status: http.StatusServiceUnavailable, PublicMessage: true}
	}

	proposals, err := parseLunaTriageProposals(output.String())
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, &hubapi.NativeError{Code: "luna_invalid_response", Message: "Luna returned an unreadable triage response", Status: http.StatusServiceUnavailable, PublicMessage: true}
	}

	now := s.deps.Clock().UTC()
	bucketOrders := make(map[string]int)
	nextBucketOrder := 0
	toWrite := make([]corestore.TriageSessionItem, 0, len(proposals))
	for idx, p := range proposals {
		wid := tracker.NativeWorkItemID(strings.TrimSpace(p.WorkItemID))
		if _, ok := allowed[wid]; !ok {
			continue
		}
		bKey := clampString(strings.TrimSpace(p.BucketKey), 128)
		bLabel := clampString(strings.TrimSpace(p.BucketLabel), 256)
		if bKey == "" {
			bKey = "general"
		}
		if bLabel == "" {
			bLabel = "General"
		}
		bOrder, seen := bucketOrders[bKey]
		if !seen {
			bOrder = nextBucketOrder
			bucketOrders[bKey] = bOrder
			nextBucketOrder++
		}
		rec := strings.ToLower(strings.TrimSpace(p.AIRecommendation))
		if !validTriageAction(rec) || (rec == corestore.TriageActionTransfer && strings.TrimSpace(p.AITargetProjectID) == "") {
			rec = corestore.TriageActionNone
		}
		var prio *int
		if p.StagedPriority != nil && *p.StagedPriority >= 0 && *p.StagedPriority <= 3 {
			v := *p.StagedPriority
			prio = &v
		}
		origin := corestore.TriageOriginNone
		if rec != corestore.TriageActionNone {
			origin = corestore.TriageOriginAIProposed
		}
		toWrite = append(toWrite, corestore.TriageSessionItem{
			OrganizationID:        scope.Organization,
			ProjectID:             scope.Project,
			SessionID:             sessionID,
			WorkItemID:            wid,
			BucketKey:             bKey,
			BucketLabel:           bLabel,
			BucketOrder:           bOrder,
			ItemOrder:             idx,
			AISummary:             clampString(strings.TrimSpace(p.AISummary), 2048),
			AIRecommendation:      rec,
			AIRationale:           clampString(strings.TrimSpace(p.AIRationale), 2048),
			AITargetProjectID:     clampString(strings.TrimSpace(p.AITargetProjectID), 256),
			StagedAction:          rec,
			StagedTargetProjectID: clampString(strings.TrimSpace(p.AITargetProjectID), 256),
			StagedPriority:        prio,
			DecisionOrigin:        origin,
			UpdatedAt:             now,
		})
	}

	if err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.authorizeTriageScope(ctx, w, scope); err != nil {
			return err
		}
		tw, ok := w.(corestore.TriageSessionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if err := tw.LockTriageSession(ctx, scope.Project, sessionID); err != nil {
			return err
		}
		existingCount, err := tw.CountTriageSessionItems(ctx, scope.Project, sessionID)
		if err != nil {
			return err
		}
		if existingCount+len(toWrite) > corestore.TriageSessionMaxItems {
			existing, listErr := tw.ListTriageSessionItems(ctx, scope.Project, sessionID, corestore.TriageSessionMaxItems)
			if listErr != nil {
				return listErr
			}
			present := make(map[tracker.NativeWorkItemID]struct{}, len(existing))
			for _, ex := range existing {
				present[ex.WorkItemID] = struct{}{}
			}
			remaining := corestore.TriageSessionMaxItems - existingCount
			bounded := make([]corestore.TriageSessionItem, 0, len(toWrite))
			for _, candidate := range toWrite {
				if _, ok := present[candidate.WorkItemID]; ok {
					bounded = append(bounded, candidate)
				} else if remaining > 0 {
					bounded = append(bounded, candidate)
					remaining--
				}
			}
			toWrite = bounded
		}
		for _, item := range toWrite {
			if _, err := tw.UpsertTriageSessionItemAI(ctx, item); err != nil {
				return err
			}
		}
		return tw.TouchTriageSessionOnUpsert(ctx, scope.Project, sessionID, now)
	}); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return TriageAnalyzeSummaryResponse{}, hubapi.NativeNotFound()
		}
		return TriageAnalyzeSummaryResponse{}, err
	}

	updatedSession, err := s.GetSummary(ctx, scope, sessionID)
	if err != nil {
		return TriageAnalyzeSummaryResponse{}, err
	}
	return TriageAnalyzeSummaryResponse{
		Session:       updatedSession,
		AnalyzedCount: len(issues),
		UpsertedCount: len(toWrite),
	}, nil
}

func parseLunaTriageProposals(raw string) ([]LunaTriageProposal, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		if idx := strings.Index(cleaned, "\n"); idx >= 0 {
			cleaned = cleaned[idx+1:]
		}
		cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	start := strings.Index(cleaned, "[")
	end := strings.LastIndex(cleaned, "]")
	if start >= 0 && end > start {
		cleaned = cleaned[start : end+1]
	}
	var proposals []LunaTriageProposal
	if err := json.Unmarshal([]byte(cleaned), &proposals); err != nil {
		return nil, err
	}
	return proposals, nil
}

func clampString(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func (s *Service) classifyTriageApplyError(err error) *ApplyItemError {
	var nativeErr *hubapi.NativeError
	if errors.As(err, &nativeErr) {
		code := nativeErr.Code
		if code == "" {
			code = "invalid_request"
		}
		msg := nativeErr.Message
		if msg == "" {
			msg = nativeErr.Error()
		}
		return &ApplyItemError{
			Code:            code,
			Message:         msg,
			CurrentRevision: int64(nativeErr.CurrentRevision),
		}
	}
	return s.deps.ClassifyFallbackError(err)
}

func validTriageSourceKind(v string) bool {
	return v == corestore.TriageSourceLocalAI || v == corestore.TriageSourceLuna || v == corestore.TriageSourceManual
}

func validTriageStatus(v string) bool {
	return v == corestore.TriageStatusWaiting || v == corestore.TriageStatusActive || v == corestore.TriageStatusCompleted || v == corestore.TriageStatusArchived
}

func validTriageAction(v string) bool {
	return v == corestore.TriageActionNone || v == corestore.TriageActionTodo || v == corestore.TriageActionBacklog || v == corestore.TriageActionCancel || v == corestore.TriageActionTransfer
}

func validTriageOrigin(v string) bool {
	return v == corestore.TriageOriginNone || v == corestore.TriageOriginAIProposed || v == corestore.TriageOriginUserEdited
}
