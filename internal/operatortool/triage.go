package operatortool

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	CreateTriageSession = "create_triage_session"
	UpsertTriageItems   = "upsert_triage_items"
	GetTriageSession    = "get_triage_session"
	ListTriageSessions  = "list_triage_sessions"

	MaxTriageUpsertItems    = 50
	MaxTriageListLimit      = 50
	MaxTriageItemsPageLimit = 50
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

func IsTriageTool(name string) bool {
	switch name {
	case CreateTriageSession, UpsertTriageItems, GetTriageSession, ListTriageSessions:
		return true
	default:
		return false
	}
}

func TriageCatalog() []Definition {
	return []Definition{
		createTriageSessionDefinition(),
		upsertTriageItemsDefinition(),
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

func validateToolSchema(raw json.RawMessage, schemaJSON json.RawMessage) error {
	var schema argumentSchema
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return err
	}
	return validateArgumentSchema(raw, schema)
}
