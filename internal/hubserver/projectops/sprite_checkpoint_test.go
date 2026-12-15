package projectops

import (
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
)

func TestLatestSpriteCheckpointIDExcludesPerMemberCheckpoints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		payload    string
		explicitID string
		wantID     string
		wantErr    error
	}{
		{
			name: "skips newer recovery-only, customer bootstrap, toolchain update, and unlabelled checkpoints",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v3","comment":"Detent runner customer bootstrap","create_time":"2026-12-03T10:00:00Z"},
				{"id":"v4","comment":"","create_time":"2026-12-04T10:00:00Z"},
				{"id":"v5","comment":"toolchain update","create_time":"2026-12-05T10:00:00Z"}
			]`,
			wantID: "v1",
		},
		{
			name: "rejects when only per-member recovery, arbitrary post-signing, or unlabelled checkpoints exist",
			payload: `[
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v3","comment":"Detent runner customer bootstrap","create_time":"2026-12-03T10:00:00Z"},
				{"id":"v4","create_time":"2026-12-04T10:00:00Z"},
				{"id":"v5","comment":"toolchain update","create_time":"2026-12-05T10:00:00Z"}
			]`,
			wantErr: sprites.ErrValidation,
		},
		{
			name: "explicit checkpoint ID accepts eligible template checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"}
			]`,
			explicitID: "v1",
			wantID:     "v1",
		},
		{
			name: "explicit checkpoint ID rejects recovery-only checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"}
			]`,
			explicitID: "v2",
			wantErr:    sprites.ErrValidation,
		},
		{
			name: "explicit checkpoint ID rejects post-signing toolchain update checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v5","comment":"toolchain update","create_time":"2026-12-05T10:00:00Z"}
			]`,
			explicitID: "v5",
			wantErr:    sprites.ErrValidation,
		},
		{
			name: "explicit checkpoint ID rejects unlabelled checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v4","comment":"","create_time":"2026-12-04T10:00:00Z"}
			]`,
			explicitID: "v4",
			wantErr:    sprites.ErrValidation,
		},
		{
			name: "explicit checkpoint ID rejects missing checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"}
			]`,
			explicitID: "v999",
			wantErr:    sprites.ErrValidation,
		},
		{
			name: "skips template-labelled checkpoint taken after per-member recovery checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v6","comment":"base template","create_time":"2026-12-06T10:00:00Z"}
			]`,
			wantID: "v1",
		},
		{
			name: "explicit checkpoint ID rejects template-labelled checkpoint taken after per-member recovery checkpoint",
			payload: `[
				{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},
				{"id":"v2","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-02T10:00:00Z"},
				{"id":"v6","comment":"base template","create_time":"2026-12-06T10:00:00Z"}
			]`,
			explicitID: "v6",
			wantErr:    sprites.ErrValidation,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := selectEligibleSpriteCheckpointID([]byte(tc.payload), tc.explicitID)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("selectEligibleSpriteCheckpointID() err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectEligibleSpriteCheckpointID() error = %v", err)
			}
			if got != tc.wantID {
				t.Fatalf("selectEligibleSpriteCheckpointID() = %q, want %q", got, tc.wantID)
			}
		})
	}
}
