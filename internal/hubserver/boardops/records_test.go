package boardops

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHydrateBoardRecordActorNames(t *testing.T) {
	t.Parallel()
	names := map[string]string{
		"person":  "Example Person",
		"service": "Example Service",
	}
	service := New(Deps{
		HydrateWorkItemActorNames: func(_ context.Context, _ tracker.OrganizationID, issues []*tracker.NativeIssue) error {
			for _, issue := range issues {
				if display, ok := names[issue.Actor.PrincipalID]; ok {
					issue.Actor.DisplayName = display
				}
			}
			return nil
		},
	})
	var records []viewstore.BoardRecord
	for _, principal := range []string{"person", "service"} {
		issue := tracker.NativeIssue{Actor: tracker.Actor{Kind: "human", PrincipalID: principal}}
		raw, err := json.Marshal(issue)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, viewstore.BoardRecord{PageIssue: &issue, ListBytes: len(raw)})
	}
	work := append([]viewstore.BoardRecord(nil), records...)
	if err := service.hydrateBoardRecordActorNames(t.Context(), "org_example", records, work); err != nil {
		t.Fatal(err)
	}
	for _, group := range [][]viewstore.BoardRecord{records, work} {
		for _, row := range group {
			actor := row.PageIssue.Actor
			if actor.Kind != "human" || actor.DisplayName != names[actor.PrincipalID] {
				t.Fatalf("hydrated actor=%+v", actor)
			}
			raw, err := json.Marshal(row.PageIssue)
			if err != nil || row.ListBytes != len(raw) {
				t.Fatalf("page bytes=%d encoded=%d error=%v", row.ListBytes, len(raw), err)
			}
		}
	}
	currentName, missingName := names["service"], ""
	for _, test := range []struct {
		name, principal, stored, want string
		loaded                        *string
	}{
		{"loaded current", "service", "Previous name", currentName, &currentName},
		{"loaded absent", "missing", "External <actor>", "External <actor>", &missingName},
		{"unloaded absent", "missing", "External <actor>", "External <actor>", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := tracker.NativeIssue{Actor: tracker.Actor{Kind: "integration", PrincipalID: test.principal, ViaKey: "recorded-key", DisplayName: test.stored, Agent: "Recorded assistant"}}
			raw, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			records := []viewstore.BoardRecord{{PageIssue: &original, ActorDisplayName: test.loaded, ListBytes: len(raw)}}
			work := append([]viewstore.BoardRecord(nil), records...)
			if err := service.hydrateBoardRecordActorNames(t.Context(), "org_example", records, work); err != nil {
				t.Fatal(err)
			}
			if original.Actor.DisplayName != test.stored || records[0].PageIssue == work[0].PageIssue {
				t.Fatalf("hydration changed original actor or reused issue pointer: %+v", original.Actor)
			}
			want := original.Actor
			want.DisplayName = test.want
			for _, row := range []viewstore.BoardRecord{records[0], work[0]} {
				if row.PageIssue == &original || row.PageIssue.Actor != want {
					t.Fatalf("hydrated actor=%+v want=%+v", row.PageIssue.Actor, want)
				}
				raw, err := json.Marshal(row.PageIssue)
				if err != nil || row.ListBytes != len(raw) {
					t.Fatalf("page bytes=%d encoded=%d error=%v", row.ListBytes, len(raw), err)
				}
			}
		})
	}
}
