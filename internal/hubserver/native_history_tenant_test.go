package hubserver

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReadTenantCollaborationEventLegacyRunDetailFallback(t *testing.T) {
	t.Parallel()
	store := &memoryRunDetails{}
	service := &Service{config: Config{RunDetails: store}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	storedRun := hubrecords.StoredRun{
		NativeRunData: tracker.NativeRunData{
			AttemptID:    "attempt_legacy_01",
			RunID:        "run_legacy_01",
			LeaseID:      "lease_legacy_01",
			FencingToken: 1,
			Sequence:     1,
			Outcome:      "succeeded",
		},
		Detail: &hubrecords.RunDetailReference{
			AttachmentID: "att_0123456789abcdef0123456789abcdef",
			Organization: "org_example",
			Entry:        "attempt_legacy_01:1",
		},
	}
	runJSON, err := json.Marshal(storedRun)
	if err != nil {
		t.Fatal(err)
	}
	baseEvent := tracker.CollaborationEvent{
		ID:                "evt_legacy_01",
		OrganizationID:    "org_example",
		ProjectID:         "prj_example",
		AggregateType:     "issue",
		AggregateID:       "wi_example",
		AggregateSequence: 1,
		Type:              "run.completed",
		SchemaVersion:     1,
		Actor:             tracker.Actor{Kind: "worker", PrincipalID: "runner_example"},
		RecordedAt:        now,
	}
	baseRaw, err := json.Marshal(baseEvent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(baseRaw, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope["data"] = map[string]any{"run": json.RawMessage(runJSON)}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.StoreDetail(t.Context(), "org_example", raw)
	if err != nil {
		t.Fatal(err)
	}
	record := eventstore.Event{
		ID:                  "evt_legacy_01",
		OrganizationID:      "org_example",
		ProjectID:           "prj_example",
		WorkItemID:          "wi_example",
		Sequence:            1,
		Type:                "run.completed",
		SchemaVersion:       1,
		ActorKind:           "worker",
		ActorPrincipalID:    "runner_example",
		RunID:               "run_legacy_01",
		AttemptID:           "attempt_legacy_01",
		RecordedAt:          now,
		PayloadObjectKey:    ref.Key,
		PayloadSHA256:       ref.SHA256,
		PayloadBytes:        ref.CompressedSize,
		PayloadContentBytes: ref.UncompressedSize,
	}

	for _, decode := range []bool{false, true} {
		got, _, err := service.readTenantCollaborationEventWithDetail(service.runDetailContext(t.Context()), record, decode)
		if err != nil {
			t.Fatalf("decode=%v unexpected error: %v", decode, err)
		}
		if got.Data.Run == nil || got.Data.Run.AttemptID != "attempt_legacy_01" || got.Data.Run.Outcome != "succeeded" {
			t.Fatalf("decode=%v got run = %+v", decode, got.Data.Run)
		}
	}

	record.PayloadSHA256 = artifact.Digest([]byte("tampered"))
	if _, _, err := service.readTenantCollaborationEventWithDetail(service.runDetailContext(t.Context()), record, true); err == nil {
		t.Fatal("expected integrity error on tampered payload")
	}
}
