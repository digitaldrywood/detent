package triagesessions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestTriageItemCursorRoundTripAndBound(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		item corestore.TriageSessionItem
	}{
		{
			name: "ordinary key",
			item: corestore.TriageSessionItem{
				BucketOrder: 2,
				BucketKey:   "ready",
				ItemOrder:   42,
				WorkItemID:  "wi_0123456789abcdef0123456789abcdef",
			},
		},
		{
			name: "128-byte ampersand bucket key",
			item: corestore.TriageSessionItem{
				BucketOrder: 1000,
				BucketKey:   strings.Repeat("&", 128),
				ItemOrder:   10000,
				WorkItemID:  "wi_0123456789abcdef0123456789abcdef",
			},
		},
		{
			name: "max-length control-char bucket key and work item id",
			item: corestore.TriageSessionItem{
				BucketOrder: 1000,
				BucketKey:   strings.Repeat("\x01", 128),
				ItemOrder:   10000,
				WorkItemID:  tracker.NativeWorkItemID(strings.Repeat("w", 256)),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			encoded, err := encodeTriageItemCursor(tc.item)
			if err != nil {
				t.Fatalf("encodeTriageItemCursor: %v", err)
			}
			if len(encoded) > 1024 {
				t.Fatalf("encoded cursor length = %d, want <= 1024", len(encoded))
			}
			rawArgs, err := json.Marshal(map[string]any{
				"project_id": "project_example",
				"session_id": "ts_1",
				"cursor":     encoded,
			})
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			decodedArgs, err := operatortool.DecodeGetTriageSession(rawArgs)
			if err != nil {
				t.Fatalf("DecodeGetTriageSession rejected encoded cursor (len=%d): %v", len(encoded), err)
			}
			decoded, err := decodeTriageItemCursor(decodedArgs.Cursor)
			if err != nil {
				t.Fatalf("decodeTriageItemCursor: %v", err)
			}
			want := corestore.TriageSessionItemCursor{
				BucketOrder: tc.item.BucketOrder,
				BucketKey:   tc.item.BucketKey,
				ItemOrder:   tc.item.ItemOrder,
				WorkItemID:  tc.item.WorkItemID,
			}
			if decoded != want {
				t.Fatalf("decoded cursor = %+v, want %+v", decoded, want)
			}
		})
	}

	for _, bad := range []string{"", "not-base64!!!", "AA", "AQ"} {
		if _, err := decodeTriageItemCursor(bad); err == nil {
			t.Fatalf("decodeTriageItemCursor(%q) succeeded, want error", bad)
		}
	}
}
