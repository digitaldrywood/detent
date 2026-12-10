package projectops

import (
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
)

func TestLatestSpriteCheckpointIDExcludesPerMemberCheckpoints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		payload string
		wantID  string
		wantErr error
	}{
		{
			name: "skips newer recovery-only and customer bootstrap checkpoints",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v3","comment":"Detent runner customer bootstrap","create_time":"2026-12-03T10:00:00Z"}
			]`,
			wantID: "v1",
		},
		{
			name: "rejects when only per-member recovery checkpoints exist",
			payload: `[
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v3","comment":"Detent runner customer bootstrap","create_time":"2026-12-03T10:00:00Z"}
			]`,
			wantErr: sprites.ErrValidation,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := latestSpriteCheckpointID([]byte(tc.payload))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("latestSpriteCheckpointID() err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("latestSpriteCheckpointID() error = %v", err)
			}
			if got != tc.wantID {
				t.Fatalf("latestSpriteCheckpointID() = %q, want %q", got, tc.wantID)
			}
		})
	}
}
