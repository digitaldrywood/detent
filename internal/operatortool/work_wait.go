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
	MaxWaitRunners     = 32
	DefaultWaitSeconds = 25
	MaxWaitSeconds     = 30
)

type WaitForChangesArguments struct {
	ProjectID      string   `json:"project_id,omitempty"`
	WorkItemIDs    []string `json:"work_item_ids,omitempty"`
	RunnerIDs      []string `json:"runner_ids,omitempty"`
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

type RunnerChange struct {
	RunnerID               string   `json:"runner_id"`
	Sequence               int64    `json:"sequence"`
	ConnectionStatus       string   `json:"connection_status"`
	RoutingState           string   `json:"routing_state"`
	OccupiedSlots          int      `json:"occupied_slots"`
	ConfiguredSlots        int      `json:"configured_slots"`
	VerifiedRunningRelease string   `json:"verified_running_release,omitempty"`
	ChangedFields          []string `json:"changed_fields,omitempty"`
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

type RunnerWaitForChangesResult struct {
	Cursor         string         `json:"cursor"`
	Sequence       int64          `json:"sequence"`
	Changes        []RunnerChange `json:"changes"`
	TimedOut       bool           `json:"timed_out,omitempty"`
	ResyncRequired bool           `json:"resync_required,omitempty"`
	ResyncReason   string         `json:"resync_reason,omitempty"`
	HasMore        bool           `json:"has_more,omitempty"`
}

func WaitForChangesCatalog() []Definition {
	schema := fmt.Sprintf(`{"type":"object","properties":{"project_id":{"type":"string","minLength":1,"maxLength":256},"work_item_ids":{"type":"array","minItems":1,"maxItems":%d,"uniqueItems":true,"items":{"type":"string","minLength":1,"maxLength":256}},"runner_ids":{"type":"array","minItems":1,"maxItems":%d,"uniqueItems":true,"items":{"type":"string","minLength":1,"maxLength":256}},"cursor":{"type":"string","minLength":1,"maxLength":4096},"after_sequence":{"type":"integer","minimum":0},"timeout_seconds":{"type":"integer","minimum":0,"maximum":%d}},"oneOf":[{"required":["project_id","work_item_ids"]},{"required":["runner_ids"]}],"additionalProperties":false}`, MaxWaitWorkItems, MaxWaitRunners, MaxWaitSeconds)
	d := definition(WaitForChanges, "Wait up to timeout_seconds (default 25, max 30; 0 returns immediately) for compact changes on either up to 32 canonical work_item_ids in one authorized project (pass project_id and work_item_ids) or up to 32 authorized runners in the organization (pass runner_ids without project_id). For work items, bootstrap with timeout_seconds: 0 before reading work_list or multiple items, or pass a single work_item's change_sequence as after_sequence. For runners, bootstrap with timeout_seconds: 0 before reading runner snapshots; reports compact changes only when connection_status, routing_state, occupied_slots, configured_slots, or verified_running_release changes, leaving the waiter idle on routine heartbeats and lease renewals. Pass cursor from a previous wait_for_changes response to resume across calls and reconnects. cursor and after_sequence are mutually exclusive, and after_sequence is only valid with work_item_ids. An idle wait expires with changes: [] and timed_out: true. When has_more is true, follow the returned cursor to scan remaining history. When cursor history is unavailable, expired, or permissions changed, returns resync_required: true with resync_reason and a fresh cursor so the caller can re-read snapshots and resume.", schema)
	d.Annotations.OpenWorld = true
	return []Definition{d}
}

func DecodeWaitForChangesArguments(raw json.RawMessage) (WaitForChangesArguments, error) {
	var args WaitForChangesArguments
	if err := DecodeArguments(raw, &args); err != nil {
		return WaitForChangesArguments{}, err
	}
	hasWorkItems := len(args.WorkItemIDs) > 0
	hasRunners := len(args.RunnerIDs) > 0
	if hasWorkItems == hasRunners {
		return WaitForChangesArguments{}, ErrInvalidArguments
	}
	if hasWorkItems {
		if args.ProjectID == "" || len(args.ProjectID) > 256 || strings.Contains(args.ProjectID, "/") {
			return WaitForChangesArguments{}, ErrInvalidArguments
		}
		if err := validateWaitIDs(args.WorkItemIDs, MaxWaitWorkItems); err != nil {
			return WaitForChangesArguments{}, err
		}
	} else {
		if args.ProjectID != "" || args.AfterSequence != nil {
			return WaitForChangesArguments{}, ErrInvalidArguments
		}
		if err := validateWaitIDs(args.RunnerIDs, MaxWaitRunners); err != nil {
			return WaitForChangesArguments{}, err
		}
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

func validateWaitIDs(ids []string, maxCount int) error {
	if len(ids) == 0 || len(ids) > maxCount {
		return ErrInvalidArguments
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" || len(id) > 256 || strings.Contains(id, "/") {
			return ErrInvalidArguments
		}
		if _, dup := seen[id]; dup {
			return ErrInvalidArguments
		}
		seen[id] = struct{}{}
	}
	return nil
}

func CanonicalWaitWorkItems(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

func CanonicalWaitRunners(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}
