package operatortool

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/workpad"
)

const (
	BulkMoveItems = "bulk_move_items"
	BulkEditItems = "bulk_edit_items"
	MaxBulkItems  = 50
)

type BulkMoveItemsArguments struct {
	ProjectID    string               `json:"project_id"`
	RequestID    string               `json:"request_id,omitempty"`
	TargetState  string               `json:"target_state,omitempty"`
	ReasonDetail string               `json:"reason_detail,omitempty"`
	Items        []BulkMoveItemTarget `json:"items"`
}

type BulkMoveItemTarget struct {
	Identifier       string `json:"identifier"`
	TargetState      string `json:"target_state,omitempty"`
	ExpectedRevision int64  `json:"expected_revision,string"`
	ReasonDetail     string `json:"reason_detail,omitempty"`
	WorkflowLabel    string `json:"workflow_label,omitempty"`
}

type BulkEditItemsArguments struct {
	ProjectID string               `json:"project_id"`
	RequestID string               `json:"request_id,omitempty"`
	Items     []BulkEditItemTarget `json:"items"`
}

type BulkEditItemTarget struct {
	Identifier       string    `json:"identifier"`
	ExpectedRevision int64     `json:"expected_revision,string"`
	Type             *string   `json:"type,omitempty"`
	Title            *string   `json:"title,omitempty"`
	Body             *string   `json:"body,omitempty"`
	Labels           *[]string `json:"labels,omitempty"`
	AddLabels        []string  `json:"add_labels,omitempty"`
	RemoveLabels     []string  `json:"remove_labels,omitempty"`
	Assignees        *[]string `json:"assignees,omitempty"`
	Priority         *int      `json:"priority,omitempty"`
}

func bulkMoveItemsDefinition() Definition {
	reasonLimit := strconv.Itoa(workpad.MaxFinalSummaryBytes)
	itemProperties := `"identifier":{"type":"string","minLength":1,"maxLength":256},"target_state":{"type":"string","minLength":1,"maxLength":256},` + workRevisionProperty + `,"reason_detail":{"type":"string","maxLength":` + reasonLimit + `},"workflow_label":{"type":"string","minLength":1,"maxLength":200}`
	properties := `"target_state":{"type":"string","minLength":1,"maxLength":256},"reason_detail":{"type":"string","maxLength":` + reasonLimit + `},"items":{"type":"array","minItems":1,"maxItems":` + strconv.Itoa(MaxBulkItems) + `,"items":{"type":"object","required":["identifier","expected_revision"],"properties":{` + itemProperties + `},"additionalProperties":false}}`
	return commandDefinition(BulkMoveItems, "Move a bounded batch of up to 50 items to target workflow states. Each item executes in its own short write transaction through the same authorization, workflow-transition, revision-check, and audit path as move_item, returning per-item results and aggregate succeeded_count and failed_count. Optional top-level target_state and reason_detail act as defaults overridable per item. Top-level request_id is derived deterministically per item so replaying the same batch request is safe and idempotent.", properties, `"items"`, true)
}

func bulkEditItemsDefinition() Definition {
	itemProperties := `"identifier":{"type":"string","minLength":1,"maxLength":256},` + workRevisionProperty + `,"type":{"type":"string","enum":["bug","change_request"]},"title":{"type":"string","minLength":1,"maxLength":500},"body":{"type":"string","maxLength":` + strconv.Itoa(MaxArgumentBytes) + `},"labels":{"type":"array","maxItems":64,"items":{"type":"string","minLength":1,"maxLength":200}},"add_labels":{"type":"array","minItems":1,"maxItems":64,"items":{"type":"string","minLength":1,"maxLength":200}},"remove_labels":{"type":"array","minItems":1,"maxItems":64,"items":{"type":"string","minLength":1,"maxLength":200}},"assignees":{"type":"array","maxItems":100,"items":{"type":"string","minLength":1,"maxLength":200}},"priority":{"type":"integer","minimum":0,"maximum":3}`
	properties := `"items":{"type":"array","minItems":1,"maxItems":` + strconv.Itoa(MaxBulkItems) + `,"items":{"type":"object","required":["identifier","expected_revision"],"properties":{` + itemProperties + `},"additionalProperties":false}}`
	return commandDefinition(BulkEditItems, "Edit metadata on a bounded batch of up to 50 native items within the 64 KiB argument limit. Each item executes in its own short write transaction through the same authorization, revision-check, and audit path as edit_item, returning per-item results and aggregate succeeded_count and failed_count. Supply labels to replace all labels, or add_labels and/or remove_labels for incremental label changes (cannot combine labels with add_labels or remove_labels). Top-level request_id is derived deterministically per item so replaying the same batch request is safe and idempotent.", properties, `"items"`, true)
}

func DecodeBulkMoveItems(raw json.RawMessage) (BulkMoveItemsArguments, error) {
	var request BulkMoveItemsArguments
	normalized, err := normalizeBulkItemRevisions(raw)
	if err != nil {
		return request, err
	}
	var schema argumentSchema
	if err := json.Unmarshal(bulkMoveItemsDefinition().InputSchema, &schema); err != nil {
		return request, err
	}
	if err := validateArgumentSchema(normalized, schema); err != nil {
		return request, err
	}
	if err := DecodeArguments(normalized, &request); err != nil {
		return request, err
	}
	if strings.TrimSpace(request.ProjectID) == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if strings.TrimSpace(request.RequestID) == "" {
		return request, invalidArgument("request_id", "must not be blank")
	}
	if len(request.Items) == 0 || len(request.Items) > MaxBulkItems {
		return request, invalidArgument("items", fmt.Sprintf("must contain between 1 and %d items", MaxBulkItems))
	}
	if request.TargetState != "" && strings.TrimSpace(request.TargetState) == "" {
		return request, invalidArgument("target_state", "must not be blank")
	}
	request.ReasonDetail = strings.TrimSpace(request.ReasonDetail)
	if _, ok := workpad.LastStatusBlock(request.ReasonDetail); ok {
		return request, invalidArgument("reason_detail", "must be plain text without a status block")
	}
	for i := range request.Items {
		item := &request.Items[i]
		if strings.TrimSpace(item.Identifier) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].identifier", i), "must not be blank")
		}
		if item.ExpectedRevision <= 0 {
			return request, invalidArgument(fmt.Sprintf("items[%d].expected_revision", i), "must be a positive int64 integer")
		}
		if item.TargetState != "" && strings.TrimSpace(item.TargetState) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].target_state", i), "must not be blank")
		}
		if item.TargetState == "" {
			item.TargetState = request.TargetState
		}
		if strings.TrimSpace(item.TargetState) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].target_state", i), "is required")
		}
		if item.WorkflowLabel != "" && strings.TrimSpace(item.WorkflowLabel) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].workflow_label", i), "must not be blank")
		}
		item.ReasonDetail = strings.TrimSpace(item.ReasonDetail)
		if item.ReasonDetail == "" {
			item.ReasonDetail = request.ReasonDetail
		}
		if _, ok := workpad.LastStatusBlock(item.ReasonDetail); ok {
			return request, invalidArgument(fmt.Sprintf("items[%d].reason_detail", i), "must be plain text without a status block")
		}
	}
	return request, nil
}

func DecodeBulkEditItems(raw json.RawMessage) (BulkEditItemsArguments, error) {
	var request BulkEditItemsArguments
	normalized, err := normalizeBulkItemRevisions(raw)
	if err != nil {
		return request, err
	}
	var schema argumentSchema
	if err := json.Unmarshal(bulkEditItemsDefinition().InputSchema, &schema); err != nil {
		return request, err
	}
	if err := validateArgumentSchema(normalized, schema); err != nil {
		return request, err
	}
	if err := DecodeArguments(normalized, &request); err != nil {
		return request, err
	}
	if strings.TrimSpace(request.ProjectID) == "" {
		return request, invalidArgument("project_id", "must not be blank")
	}
	if strings.TrimSpace(request.RequestID) == "" {
		return request, invalidArgument("request_id", "must not be blank")
	}
	if len(request.Items) == 0 || len(request.Items) > MaxBulkItems {
		return request, invalidArgument("items", fmt.Sprintf("must contain between 1 and %d items", MaxBulkItems))
	}
	for i := range request.Items {
		item := request.Items[i]
		if strings.TrimSpace(item.Identifier) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].identifier", i), "must not be blank")
		}
		if item.ExpectedRevision <= 0 {
			return request, invalidArgument(fmt.Sprintf("items[%d].expected_revision", i), "must be a positive int64 integer")
		}
		if item.Title != nil && strings.TrimSpace(*item.Title) == "" {
			return request, invalidArgument(fmt.Sprintf("items[%d].title", i), "must not be blank")
		}
		if item.Labels != nil && (len(item.AddLabels) > 0 || len(item.RemoveLabels) > 0) {
			return request, invalidArgument(fmt.Sprintf("items[%d].labels", i), "cannot be combined with add_labels or remove_labels")
		}
		if item.Labels != nil {
			for j, label := range *item.Labels {
				if strings.TrimSpace(label) == "" {
					return request, invalidArgument(fmt.Sprintf("items[%d].labels[%d]", i, j), "must not be blank")
				}
			}
		}
		for j, label := range item.AddLabels {
			if strings.TrimSpace(label) == "" {
				return request, invalidArgument(fmt.Sprintf("items[%d].add_labels[%d]", i, j), "must not be blank")
			}
		}
		for j, label := range item.RemoveLabels {
			if strings.TrimSpace(label) == "" {
				return request, invalidArgument(fmt.Sprintf("items[%d].remove_labels[%d]", i, j), "must not be blank")
			}
		}
		if item.Assignees != nil {
			for j, assignee := range *item.Assignees {
				if strings.TrimSpace(assignee) == "" {
					return request, invalidArgument(fmt.Sprintf("items[%d].assignees[%d]", i, j), "must not be blank")
				}
			}
		}
		if item.Type == nil && item.Title == nil && item.Body == nil && item.Labels == nil && len(item.AddLabels) == 0 && len(item.RemoveLabels) == 0 && item.Assignees == nil && item.Priority == nil {
			return request, invalidArgument(fmt.Sprintf("items[%d]", i), "at least one field is required")
		}
	}
	return request, nil
}

func normalizeBulkItemRevisions(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > MaxArgumentBytes {
		return nil, invalidArgument("arguments", fmt.Sprintf("must not exceed %d bytes", MaxArgumentBytes))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, argumentDecodeError(err)
	}
	itemsRaw, ok := fields["items"]
	if !ok {
		return raw, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(itemsRaw, &items); err != nil {
		return raw, nil
	}
	changed := false
	for i, itemRaw := range items {
		var itemFields map[string]json.RawMessage
		if err := json.Unmarshal(itemRaw, &itemFields); err != nil {
			continue
		}
		value, ok := itemFields["expected_revision"]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) == nil {
			continue
		}
		number, _, err := big.ParseFloat(string(value), 10, uint(len(value)*4+64), big.ToZero)
		if err != nil {
			return nil, invalidArgument(fmt.Sprintf("items[%d].expected_revision", i), "must be a positive int64 integer")
		}
		revision, accuracy := number.Int64()
		if accuracy != big.Exact || revision < 1 {
			return nil, invalidArgument(fmt.Sprintf("items[%d].expected_revision", i), "must be a positive int64 integer")
		}
		itemFields["expected_revision"], err = json.Marshal(strconv.FormatInt(revision, 10))
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(itemFields)
		if err != nil {
			return nil, err
		}
		items[i] = encoded
		changed = true
	}
	if !changed {
		return raw, nil
	}
	encodedItems, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	fields["items"] = encodedItems
	return json.Marshal(fields)
}
