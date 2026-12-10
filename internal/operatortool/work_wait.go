package operatortool

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	WaitForChanges     = "wait_for_changes"
	MaxWaitWorkItems   = 32
	DefaultWaitSeconds = 25
	MaxWaitSeconds     = 30
)

type WaitForChangesArguments struct {
	ProjectID      string   `json:"project_id"`
	WorkItemIDs    []string `json:"work_item_ids"`
	Cursor         string   `json:"cursor,omitempty"`
	AfterSequence  *int64   `json:"after_sequence,omitempty"`
	TimeoutSeconds *int     `json:"timeout_seconds,omitempty"`
}

type WorkItemChange struct {
	WorkItemID     string `json:"work_item_id"`
	Sequence       int64  `json:"sequence"`
	Topic          string `json:"topic"`
	Kind           string `json:"kind"`
	State          string `json:"state,omitempty"`
	Status         string `json:"status,omitempty"`
	EntityID       string `json:"entity_id,omitempty"`
	EntityRevision *int64 `json:"entity_revision,omitempty"`
	RelatedID      string `json:"related_id,omitempty"`
}

type WaitForChangesResult struct {
	ProjectID      string           `json:"project_id"`
	Cursor         string           `json:"cursor"`
	Sequence       int64            `json:"sequence"`
	Changes        []WorkItemChange `json:"changes"`
	TimedOut       bool             `json:"timed_out,omitempty"`
	ResyncRequired bool             `json:"resync_required,omitempty"`
	ResyncReason   string           `json:"resync_reason,omitempty"`
	HasMore        bool             `json:"has_more,omitempty"`
}

func WaitForChangesCatalog() []Definition {
	schema := fmt.Sprintf(`{"type":"object","required":["project_id","work_item_ids"],"properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"work_item_ids":{"type":"array","minItems":1,"maxItems":%d,"uniqueItems":true,"items":{"type":"string","minLength":1,"maxLength":256}},"cursor":{"type":"string","minLength":1,"maxLength":4096},"after_sequence":{"type":"integer","minimum":0},"timeout_seconds":{"type":"integer","minimum":0,"maximum":%d}},"additionalProperties":false}`, MaxWaitWorkItems, MaxWaitSeconds)
	d := definition(WaitForChanges, "Wait up to timeout_seconds (default 25, max 30; 0 returns immediately) for compact work item changes on up to 32 canonical work_item_ids in one authorized project. To bootstrap without a race when reading work_list or multiple items, call wait_for_changes with timeout_seconds: 0 first to obtain a cursor before reading snapshots; when reading a single item with work_item, you may also pass its snapshot-consistent change_sequence as after_sequence. Pass cursor from a previous wait_for_changes response to resume across calls and reconnects. cursor and after_sequence are mutually exclusive. An idle wait expires with changes: [] and timed_out: true. When has_more is true, follow the returned cursor to scan remaining history. When cursor history is unavailable, expired, or permissions changed, returns resync_required: true with resync_reason and a fresh cursor so the caller can re-read snapshots and resume.", schema)
	d.Annotations.OpenWorld = true
	return []Definition{d}
}

func DecodeWaitForChangesArguments(raw json.RawMessage) (WaitForChangesArguments, error) {
	var args WaitForChangesArguments
	if err := DecodeArguments(raw, &args); err != nil {
		return WaitForChangesArguments{}, err
	}
	if args.ProjectID == "" || len(args.ProjectID) > 256 || strings.Contains(args.ProjectID, "/") {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	if len(args.WorkItemIDs) == 0 || len(args.WorkItemIDs) > MaxWaitWorkItems {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	seen := make(map[string]struct{}, len(args.WorkItemIDs))
	for _, id := range args.WorkItemIDs {
		if id == "" || len(id) > 256 || strings.Contains(id, "/") {
			return WaitForChangesArguments{}, ErrInvalidArguments
		}
		if _, dup := seen[id]; dup {
			return WaitForChangesArguments{}, ErrInvalidArguments
		}
		seen[id] = struct{}{}
	}
	if args.Cursor != "" && args.AfterSequence != nil {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	if len(args.Cursor) > 4096 {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	if args.AfterSequence != nil && *args.AfterSequence < 0 {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	if args.TimeoutSeconds != nil && (*args.TimeoutSeconds < 0 || *args.TimeoutSeconds > MaxWaitSeconds) {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	return args, nil
}

func CanonicalWaitWorkItems(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}
