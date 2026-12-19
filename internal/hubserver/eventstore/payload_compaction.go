package eventstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	MaxPayloadCompactionAttempts = 64
	MaxPayloadCompactionEvents   = 64
)

var ErrPayloadRetained = errors.New("superseded payload object is still referenced")

const activitySpansOmitted = "activity_spans_omitted_read_with_board_session_history"

type PayloadCompactionPage struct {
	Events    []Event
	Examined  int
	Complete  bool
	Restarted bool
}

type PayloadCompaction struct {
	Event     Event
	Target    attachment.ArchiveReference
	ArchiveID string
	Changed   bool
}

func (c *Content) CompactObservation(ctx context.Context, row Event) (attachment.ArchiveReference, bool, error) {
	if row.Type != "run.observed" {
		return attachment.ArchiveReference{}, false, ErrInvalidRecord
	}
	raw, err := c.readRaw(ctx, row.OrganizationID, Reference(row.PayloadObjectKey, row.PayloadSHA256, row.PayloadBytes, row.PayloadContentBytes))
	if err != nil {
		return attachment.ArchiveReference{}, false, err
	}
	compact, err := summarizeObservation(raw)
	if err != nil {
		return attachment.ArchiveReference{}, false, err
	}
	if len(compact) > len(raw)/2 {
		return attachment.ArchiveReference{}, false, nil
	}
	var value tracker.CollaborationEvent
	if json.Unmarshal(compact, &value) != nil {
		return attachment.ArchiveReference{}, false, fmt.Errorf("decode compacted observation: %w", artifact.ErrIntegrity)
	}
	if _, err := validateEventRecord(row, value, nil); err != nil {
		return attachment.ArchiveReference{}, false, err
	}
	expected, _, err := attachment.PrepareArchive(string(row.OrganizationID), 1, bytes.NewReader(compact))
	if err != nil || expected.CompressedSize >= row.PayloadBytes {
		return attachment.ArchiveReference{}, false, err
	}
	ref, err := c.PreparePayload(ctx, row.OrganizationID, compact)
	if err != nil {
		return attachment.ArchiveReference{}, false, err
	}
	return ref, true, nil
}

func summarizeObservation(raw []byte) ([]byte, error) {
	var envelope, data, run, runtime map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || json.Unmarshal(envelope["data"], &data) != nil {
		return nil, fmt.Errorf("decode observation: %w", artifact.ErrIntegrity)
	}
	if len(data["run"]) > 0 && json.Unmarshal(data["run"], &run) != nil || len(run["runtime"]) > 0 && json.Unmarshal(run["runtime"], &runtime) != nil {
		return nil, fmt.Errorf("decode observation runtime: %w", artifact.ErrIntegrity)
	}
	if runtime == nil {
		return raw, nil
	}
	var activity map[string]json.RawMessage
	if len(runtime["activity"]) > 0 && json.Unmarshal(runtime["activity"], &activity) != nil {
		return nil, fmt.Errorf("decode observation activity: %w", artifact.ErrIntegrity)
	}
	if activity != nil {
		var notes []string
		if len(activity["coverage_notes"]) > 0 && json.Unmarshal(activity["coverage_notes"], &notes) != nil {
			return nil, fmt.Errorf("decode observation activity: %w", artifact.ErrIntegrity)
		}
		if !slices.Contains(notes, activitySpansOmitted) {
			notes = append(notes, activitySpansOmitted)
		}
		encoded, err := json.Marshal(notes)
		if err != nil {
			return nil, fmt.Errorf("encode compacted observation: %w", ErrInvalidRecord)
		}
		activity["spans"], activity["coverage_notes"] = json.RawMessage("[]"), encoded
		if err := nest(runtime, "activity", activity); err != nil {
			return nil, err
		}
	}
	if pipeline, ok := runtime["pipeline"]; ok {
		var stages []json.RawMessage
		var dropped int
		if json.Unmarshal(pipeline, &stages) != nil || len(runtime["pipeline_dropped"]) > 0 && json.Unmarshal(runtime["pipeline_dropped"], &dropped) != nil {
			return nil, fmt.Errorf("decode observation pipeline: %w", artifact.ErrIntegrity)
		}
		delete(runtime, "pipeline")
		if dropped += len(stages); dropped > 0 {
			runtime["pipeline_dropped"] = json.RawMessage(fmt.Appendf(nil, "%d", dropped))
		}
	}
	var validation map[string]json.RawMessage
	if len(runtime["validation"]) > 0 && json.Unmarshal(runtime["validation"], &validation) != nil {
		return nil, fmt.Errorf("decode observation validation: %w", artifact.ErrIntegrity)
	}
	if validation != nil {
		for _, detail := range []string{"findings", "base_reproduction", "evidence_artifact", "pipeline", "evidence"} {
			delete(validation, detail)
		}
		if output := string(validation["output"]); output != "" && output != `""` {
			validation["output"], validation["output_truncated"] = json.RawMessage(`""`), json.RawMessage("true")
		}
		if err := nest(runtime, "validation", validation); err != nil {
			return nil, err
		}
	}
	if err := nest(run, "runtime", runtime); err != nil {
		return nil, err
	}
	if err := nest(data, "run", run); err != nil {
		return nil, err
	}
	if err := nest(envelope, "data", data); err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func nest(parent map[string]json.RawMessage, key string, child map[string]json.RawMessage) error {
	raw, err := json.Marshal(child)
	if err != nil {
		return fmt.Errorf("encode compacted observation: %w", ErrInvalidRecord)
	}
	parent[key] = raw
	return nil
}
