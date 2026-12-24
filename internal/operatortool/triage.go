package operatortool

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	CreateTriageSession   = "create_triage_session"
	UpdateTriageSession   = "update_triage_session"
	UpsertTriageItems     = "upsert_triage_items"
	UpdateTriageItemStage = "update_triage_item_stage"
	ClearTriageBucket     = "clear_triage_bucket"
	ApplyTriageSession    = "apply_triage_session"
	AnalyzeTriageSession  = "analyze_triage_session"
	GetTriageSession      = "get_triage_session"
	ListTriageSessions    = "list_triage_sessions"

	MaxTriageUpsertItems    = 50
	MaxTriageListLimit      = 50
	MaxTriageItemsPageLimit = 50
	MaxTriageApplyItems     = 25
	MaxTriageAnalyzeLimit   = 50
)

type CreateTriageSessionArguments struct {
	ProjectID  string `json:"project_id"`
	RequestID  string `json:"request_id"`
	Title      string `json:"title,omitempty"`
	SourceKind string `json:"source_kind,omitempty"`
}

type UpsertTriageItemsArguments struct {
	ProjectID string                   `json:"project_id"`
	RequestID string                   `json:"request_id"`
	SessionID string                   `json:"session_id"`
	Items     []UpsertTriageItemTarget `json:"items"`
}

type UpsertTriageItemTarget struct {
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

type GetTriageSessionArguments struct {
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
	BucketKey string `json:"bucket_key,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

type ListTriageSessionsArguments struct {
	ProjectID string `json:"project_id"`
	Status    string `json:"status,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type UpdateTriageSessionArguments struct {
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status,omitempty"`
}

type UpdateTriageItemStageArguments struct {
	ProjectID             string `json:"project_id"`
	SessionID             string `json:"session_id"`
	WorkItemID            string `json:"work_item_id"`
	StagedAction          string `json:"staged_action,omitempty"`
	StagedTargetProjectID string `json:"staged_target_project_id,omitempty"`
	StagedPriority        *int   `json:"staged_priority,omitempty"`
	StagedNote            string `json:"staged_note,omitempty"`
	DecisionOrigin        string `json:"decision_origin,omitempty"`
}

type ClearTriageBucketArguments struct {
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
	BucketKey string `json:"bucket_key"`
}

type ApplyTriageSessionArguments struct {
	ProjectID       string            `json:"project_id"`
	RequestID       string            `json:"request_id"`
	SessionID       string            `json:"session_id"`
	BucketKey       string            `json:"bucket_key,omitempty"`
	WorkItemIDs     []string          `json:"work_item_ids,omitempty"`
	RetryFailedOnly bool              `json:"retry_failed_only,omitempty"`
	Revisions       map[string]int64  `json:"revisions,omitempty"`
	ExpectedActions map[string]string `json:"expected_actions,omitempty"`
}

type AnalyzeTriageSessionArguments struct {
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
	Scope     string `json:"scope,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Focus     string `json:"focus,omitempty"`
}

func IsTriageTool(name string) bool {
	switch name {
	case CreateTriageSession, UpdateTriageSession, UpsertTriageItems, UpdateTriageItemStage, ClearTriageBucket, ApplyTriageSession, AnalyzeTriageSession, GetTriageSession, ListTriageSessions:
		return true
	default:
		return false
	}
}

func TriageCatalog() []Definition {
	return []Definition{
		createTriageSessionDefinition(),
		updateTriageSessionDefinition(),
		upsertTriageItemsDefinition(),
		updateTriageItemStageDefinition(),
		clearTriageBucketDefinition(),
		applyTriageSessionDefinition(),
		analyzeTriageSessionDefinition(),
		getTriageSessionDefinition(),
		listTriageSessionsDefinition(),
	}
}

func createTriageSessionDefinition() Definition {
	return Definition{
		Name:        CreateTriageSession,
		Description: "Create a persisted Backlog Triage Session for a project. Defaults to source_kind=local_ai in waiting state so a local AI can populate buckets and recommendations via upsert_triage_items. Idempotent by request_id. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","request_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"request_id":{"type":"string","minLength":1,"maxLength":128},"title":{"type":"string","minLength":1,"maxLength":256},"source_kind":{"type":"string","enum":["local_ai","luna","manual"]}},"additionalProperties":false}`),
		Annotations: Annotations{Idempotent: true, OpenWorld: true},
		Meta:        toolset(CreateTriageSession),
	}
}

func upsertTriageItemsDefinition() Definition {
	itemProperties := strings.Join([]string{
		`"work_item_id":{"type":"string","minLength":1,"maxLength":256}`,
		`"bucket_key":{"type":"string","minLength":1,"maxLength":128}`,
		`"bucket_label":{"type":"string","minLength":1,"maxLength":256}`,
		`"bucket_order":{"type":"integer","minimum":0,"maximum":1000}`,
		`"item_order":{"type":"integer","minimum":0,"maximum":10000}`,
		`"ai_summary":{"type":"string","maxLength":2048}`,
		`"ai_recommendation":{"type":"string","enum":["todo","backlog","cancel","transfer","none"]}`,
		`"ai_rationale":{"type":"string","maxLength":2048}`,
		`"ai_target_project_id":{"type":"string","maxLength":256}`,
		`"staged_priority":{"type":"integer","minimum":0,"maximum":3}`,
		`"staged_note":{"type":"string","maxLength":2048}`,
	}, ",")
	properties := `"session_id":{"type":"string","minLength":1,"maxLength":128},"items":{"type":"array","minItems":1,"maxItems":` + strconv.Itoa(MaxTriageUpsertItems) + `,"items":{"type":"object","required":["work_item_id","bucket_key","bucket_label"],"properties":{` + itemProperties + `},"additionalProperties":false}}`
	return commandDefinition(
		UpsertTriageItems,
		"Upsert a bounded batch of up to 50 items into a Backlog Triage Session. Pre-stages staged_action to ai_recommendation with decision_origin=ai_proposed unless the user has already edited the item. Transitions a waiting session to active. Returns a compact summary (session status/counts, upserted_count, and any skipped_item_ids) rather than the full item list; use get_triage_session to paginate stored items. Idempotent by request_id. Hidden from Reporters.",
		properties,
		`"session_id","items"`,
		true,
	)
}

func getTriageSessionDefinition() Definition {
	return Definition{
		Name:        GetTriageSession,
		Description: "Read a Backlog Triage Session and a bounded page of its ordered items for a project. Returns session counts, compact item metadata (omitting full issue bodies; use work_item for full body text), and next_cursor/has_more when more items remain. Filter with bucket_key and paginate with cursor and limit (default and max " + strconv.Itoa(MaxTriageItemsPageLimit) + "). Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","session_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"session_id":{"type":"string","minLength":1,"maxLength":128},"bucket_key":{"type":"string","minLength":1,"maxLength":128},"limit":{"type":"integer","minimum":1,"maximum":` + strconv.Itoa(MaxTriageItemsPageLimit) + `},"cursor":{"type":"string","minLength":1,"maxLength":1024}},"additionalProperties":false}`),
		Annotations: Annotations{ReadOnly: true, Idempotent: true},
		Meta:        toolset(GetTriageSession),
	}
}

func listTriageSessionsDefinition() Definition {
	return Definition{
		Name:        ListTriageSessions,
		Description: "List Backlog Triage Sessions for a project, ordered by most recently updated. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"status":{"type":"string","enum":["waiting","active","completed","archived"]},"limit":{"type":"integer","minimum":1,"maximum":` + strconv.Itoa(MaxTriageListLimit) + `}},"additionalProperties":false}`),
		Annotations: Annotations{ReadOnly: true, Idempotent: true},
		Meta:        toolset(ListTriageSessions),
	}
}

func updateTriageSessionDefinition() Definition {
	return Definition{
		Name:        UpdateTriageSession,
		Description: "Rename a Backlog Triage Session or transition its status (waiting, active, completed, archived). Supply title, status, or both. Returns a compact session summary. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","session_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"session_id":{"type":"string","minLength":1,"maxLength":128},"title":{"type":"string","minLength":1,"maxLength":256},"status":{"type":"string","enum":["waiting","active","completed","archived"]}},"additionalProperties":false}`),
		Annotations: Annotations{Idempotent: true, OpenWorld: true},
		Meta:        toolset(UpdateTriageSession),
	}
}

func updateTriageItemStageDefinition() Definition {
	return Definition{
		Name:        UpdateTriageItemStage,
		Description: "Update a single Backlog Triage Session item's staged action, priority, target project, note, or decision origin. Defaults decision_origin to user_edited when staging a decision so subsequent AI upserts do not overwrite it. Returns the updated item record. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","session_id","work_item_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"session_id":{"type":"string","minLength":1,"maxLength":128},"work_item_id":{"type":"string","minLength":1,"maxLength":256},"staged_action":{"type":"string","enum":["todo","backlog","cancel","transfer","none"]},"staged_target_project_id":{"type":"string","maxLength":256},"staged_priority":{"type":"integer","minimum":0,"maximum":3},"staged_note":{"type":"string","maxLength":2048},"decision_origin":{"type":"string","enum":["ai_proposed","user_edited","none"]}},"additionalProperties":false}`),
		Annotations: Annotations{Idempotent: true, OpenWorld: true},
		Meta:        toolset(UpdateTriageItemStage),
	}
}

func clearTriageBucketDefinition() Definition {
	return Definition{
		Name:        ClearTriageBucket,
		Description: "Clear staged decisions and errors for all pending items in a single bucket of a Backlog Triage Session. Returns a compact session summary rather than the full item list. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","session_id","bucket_key"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"session_id":{"type":"string","minLength":1,"maxLength":128},"bucket_key":{"type":"string","minLength":1,"maxLength":128}},"additionalProperties":false}`),
		Annotations: Annotations{Idempotent: true, OpenWorld: true},
		Meta:        toolset(ClearTriageBucket),
	}
}

func applyTriageSessionDefinition() Definition {
	properties := strings.Join([]string{
		`"session_id":{"type":"string","minLength":1,"maxLength":128}`,
		`"bucket_key":{"type":"string","minLength":1,"maxLength":128}`,
		`"work_item_ids":{"type":"array","minItems":1,"maxItems":` + strconv.Itoa(MaxTriageApplyItems) + `,"items":{"type":"string","minLength":1,"maxLength":256}}`,
		`"retry_failed_only":{"type":"boolean"}`,
		`"revisions":{"type":"object","maxProperties":` + strconv.Itoa(MaxTriageUpsertItems) + `,"additionalProperties":{"type":"integer","minimum":1}}`,
		`"expected_actions":{"type":"object","maxProperties":` + strconv.Itoa(MaxTriageUpsertItems) + `,"additionalProperties":{"type":"string","enum":["todo","backlog","cancel","transfer","none"]}}`,
	}, ",")
	return commandDefinition(
		ApplyTriageSession,
		"Apply a bounded batch of up to "+strconv.Itoa(MaxTriageApplyItems)+" decided items in a Backlog Triage Session (todo moves, priority updates, backlog notes, cancellations, or cross-project transfers). Enforces expected_actions conflict checks and revision fencing, and returns remaining_count/has_more for subsequent batches. Idempotent by request_id. Hidden from Reporters.",
		properties,
		`"session_id"`,
		true,
	)
}

func analyzeTriageSessionDefinition() Definition {
	return Definition{
		Name:        AnalyzeTriageSession,
		Description: "Run Luna backlog analysis on a bounded slice (default 25, max " + strconv.Itoa(MaxTriageAnalyzeLimit) + ") of Backlog items for a Backlog Triage Session when Luna is configured on the Hub. Preserves user_edited overrides and returns a compact session summary (analyzed_count, upserted_count, and session counts) rather than the full item list. Hidden from Reporters.",
		InputSchema: json.RawMessage(`{"type":"object","required":["project_id","session_id"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"session_id":{"type":"string","minLength":1,"maxLength":128},"scope":{"type":"string","enum":["all","p0_p1","oldest","newest"]},"limit":{"type":"integer","minimum":1,"maximum":` + strconv.Itoa(MaxTriageAnalyzeLimit) + `},"focus":{"type":"string","maxLength":1024}},"additionalProperties":false}`),
		Annotations: Annotations{OpenWorld: true},
		Meta:        toolset(AnalyzeTriageSession),
	}
}

func DecodeCreateTriageSession(raw json.RawMessage) (CreateTriageSessionArguments, error) {
	var request CreateTriageSessionArguments
	if err := validateToolSchema(raw, createTriageSessionDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.Title = strings.TrimSpace(request.Title)
	request.SourceKind = strings.TrimSpace(request.SourceKind)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.RequestID == "" {
		return request, invalidArgument("request_id", "must not be blank")
	}
	if request.SourceKind == "" {
		request.SourceKind = "local_ai"
	}
	if request.Title == "" {
		request.Title = "Backlog Triage"
	}
	return request, nil
}

func DecodeUpsertTriageItems(raw json.RawMessage) (UpsertTriageItemsArguments, error) {
	var request UpsertTriageItemsArguments
	if err := validateToolSchema(raw, upsertTriageItemsDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.RequestID == "" {
		return request, invalidArgument("request_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if len(request.Items) == 0 || len(request.Items) > MaxTriageUpsertItems {
		return request, invalidArgument("items", fmt.Sprintf("must contain between 1 and %d items", MaxTriageUpsertItems))
	}
	for i := range request.Items {
		item := &request.Items[i]
		item.WorkItemID = strings.TrimSpace(item.WorkItemID)
		item.BucketKey = strings.TrimSpace(item.BucketKey)
		item.BucketLabel = strings.TrimSpace(item.BucketLabel)
		item.AISummary = strings.TrimSpace(item.AISummary)
		item.AIRecommendation = strings.TrimSpace(item.AIRecommendation)
		item.AIRationale = strings.TrimSpace(item.AIRationale)
		item.AITargetProjectID = strings.TrimSpace(item.AITargetProjectID)
		item.StagedNote = strings.TrimSpace(item.StagedNote)
		if item.WorkItemID == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].work_item_id", i), "must not be blank")
		}
		if item.BucketKey == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].bucket_key", i), "must not be blank")
		}
		if item.BucketLabel == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].bucket_label", i), "must not be blank")
		}
		if item.AIRecommendation == "" {
			item.AIRecommendation = "none"
		}
		if item.AIRecommendation == "transfer" && item.AITargetProjectID == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].ai_target_project_id", i), "is required when ai_recommendation is transfer")
		}
	}
	return request, nil
}

func DecodeGetTriageSession(raw json.RawMessage) (GetTriageSessionArguments, error) {
	var request GetTriageSessionArguments
	if err := validateToolSchema(raw, getTriageSessionDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	rawBucketKey := request.BucketKey
	rawCursor := request.Cursor
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.BucketKey = strings.TrimSpace(request.BucketKey)
	request.Cursor = strings.TrimSpace(request.Cursor)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if rawBucketKey != "" && request.BucketKey == "" {
		return request, invalidArgument("bucket_key", "must not be blank")
	}
	if rawCursor != "" && request.Cursor == "" {
		return request, invalidArgument("cursor", "must not be blank")
	}
	if request.Limit == 0 {
		request.Limit = MaxTriageItemsPageLimit
	}
	return request, nil
}

func DecodeListTriageSessions(raw json.RawMessage) (ListTriageSessionsArguments, error) {
	var request ListTriageSessionsArguments
	if err := validateToolSchema(raw, listTriageSessionsDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.Status = strings.TrimSpace(request.Status)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.Limit == 0 {
		request.Limit = MaxTriageListLimit
	}
	return request, nil
}

func DecodeUpdateTriageSession(raw json.RawMessage) (UpdateTriageSessionArguments, error) {
	var request UpdateTriageSessionArguments
	if err := validateToolSchema(raw, updateTriageSessionDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	rawTitle := request.Title
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.Title = strings.TrimSpace(request.Title)
	request.Status = strings.TrimSpace(request.Status)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if rawTitle != "" && request.Title == "" {
		return request, invalidArgument("title", "must not be blank")
	}
	if request.Title == "" && request.Status == "" {
		return request, invalidArgument("title", "title or status is required")
	}
	return request, nil
}

func DecodeUpdateTriageItemStage(raw json.RawMessage) (UpdateTriageItemStageArguments, error) {
	var request UpdateTriageItemStageArguments
	if err := validateToolSchema(raw, updateTriageItemStageDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.WorkItemID = strings.TrimSpace(request.WorkItemID)
	request.StagedAction = strings.TrimSpace(request.StagedAction)
	request.StagedTargetProjectID = strings.TrimSpace(request.StagedTargetProjectID)
	request.StagedNote = strings.TrimSpace(request.StagedNote)
	request.DecisionOrigin = strings.TrimSpace(request.DecisionOrigin)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if request.WorkItemID == "" {
		return request, invalidArgument("work_item_id", "must not be blank")
	}
	if request.StagedAction == "" {
		request.StagedAction = "none"
	}
	if request.StagedAction == "transfer" && request.StagedTargetProjectID == "" {
		return request, invalidArgument("staged_target_project_id", "is required when staged_action is transfer")
	}
	return request, nil
}

func DecodeClearTriageBucket(raw json.RawMessage) (ClearTriageBucketArguments, error) {
	var request ClearTriageBucketArguments
	if err := validateToolSchema(raw, clearTriageBucketDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.BucketKey = strings.TrimSpace(request.BucketKey)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if request.BucketKey == "" {
		return request, invalidArgument("bucket_key", "must not be blank")
	}
	return request, nil
}

func DecodeApplyTriageSession(raw json.RawMessage) (ApplyTriageSessionArguments, error) {
	var request ApplyTriageSessionArguments
	normalized, err := normalizeTriageApplyRevisions(raw)
	if err != nil {
		return request, err
	}
	if err := validateToolSchema(normalized, applyTriageSessionDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(normalized, &request); err != nil {
		return request, err
	}
	rawBucketKey := request.BucketKey
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.BucketKey = strings.TrimSpace(request.BucketKey)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.RequestID == "" {
		return request, invalidArgument("request_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if rawBucketKey != "" && request.BucketKey == "" {
		return request, invalidArgument("bucket_key", "must not be blank")
	}
	for i := range request.WorkItemIDs {
		request.WorkItemIDs[i] = strings.TrimSpace(request.WorkItemIDs[i])
		if request.WorkItemIDs[i] == "" {
			return request, invalidArgument(fmt.Sprintf("work_item_ids[%d]", i), "must not be blank")
		}
	}
	if len(request.Revisions) > 0 {
		cleaned := make(map[string]int64, len(request.Revisions))
		for k, v := range request.Revisions {
			trimmed := strings.TrimSpace(k)
			if trimmed == "" || len(trimmed) > 256 {
				return request, invalidArgument("revisions", "keys must be between 1 and 256 bytes")
			}
			cleaned[trimmed] = v
		}
		request.Revisions = cleaned
	}
	if len(request.ExpectedActions) > 0 {
		cleaned := make(map[string]string, len(request.ExpectedActions))
		for k, v := range request.ExpectedActions {
			trimmed := strings.TrimSpace(k)
			if trimmed == "" || len(trimmed) > 256 {
				return request, invalidArgument("expected_actions", "keys must be between 1 and 256 bytes")
			}
			cleaned[trimmed] = v
		}
		request.ExpectedActions = cleaned
	}
	return request, nil
}

func DecodeAnalyzeTriageSession(raw json.RawMessage) (AnalyzeTriageSessionArguments, error) {
	var request AnalyzeTriageSessionArguments
	if err := validateToolSchema(raw, analyzeTriageSessionDefinition().InputSchema); err != nil {
		return request, err
	}
	if err := DecodeArguments(raw, &request); err != nil {
		return request, err
	}
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.Scope = strings.TrimSpace(request.Scope)
	request.Focus = strings.TrimSpace(request.Focus)
	if request.ProjectID == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if request.SessionID == "" {
		return request, invalidArgument("session_id", "must not be blank")
	}
	if request.Scope == "" {
		request.Scope = "all"
	}
	if request.Limit == 0 {
		request.Limit = 25
	}
	return request, nil
}

func normalizeTriageApplyRevisions(raw json.RawMessage) (json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return raw, nil
	}
	rawRevs, ok := top["revisions"]
	if !ok || strings.TrimSpace(string(rawRevs)) == "null" {
		return raw, nil
	}
	var revMap map[string]json.RawMessage
	if err := json.Unmarshal(rawRevs, &revMap); err != nil {
		return raw, nil
	}
	changed := false
	for k, v := range revMap {
		trimmed := strings.TrimSpace(string(v))
		if len(trimmed) == 0 || trimmed[0] != '"' {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 1 || strconv.FormatInt(n, 10) != s {
			continue
		}
		revMap[k] = json.RawMessage(s)
		changed = true
	}
	if !changed {
		return raw, nil
	}
	encodedRevs, err := json.Marshal(revMap)
	if err != nil {
		return nil, err
	}
	top["revisions"] = encodedRevs
	return json.Marshal(top)
}

func validateToolSchema(raw json.RawMessage, schemaJSON json.RawMessage) error {
	var schema argumentSchema
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return err
	}
	return validateArgumentSchema(raw, schema)
}
