package nativechange

import (
	"context"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHydrateOmittedDiscussionPaginationCompleteness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		maxPages    int
		pages       []tracker.Page[tracker.NativeComment]
		wantOmitted bool
		wantCount   int
	}{
		{
			name:     "complete pagination clears omitted discussion",
			maxPages: 3,
			pages: []tracker.Page[tracker.NativeComment]{
				{
					Items:      []tracker.NativeComment{{ID: "cmt-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "u1"}, Body: "first"}},
					NextCursor: "cur-2",
				},
				{
					Items: []tracker.NativeComment{{ID: "cmt-2", Actor: tracker.Actor{Kind: "human", PrincipalID: "u1"}, Body: "please also handle empty input"}},
				},
			},
			wantOmitted: false,
			wantCount:   2,
		},
		{
			name:     "partial pagination hitting page limit keeps discussion omitted",
			maxPages: 2,
			pages: []tracker.Page[tracker.NativeComment]{
				{
					Items:      []tracker.NativeComment{{ID: "cmt-1", Body: "page 1"}},
					NextCursor: "cur-2",
				},
				{
					Items:      []tracker.NativeComment{{ID: "cmt-2", Body: "page 2"}},
					NextCursor: "cur-3",
				},
			},
			wantOmitted: true,
			wantCount:   2,
		},
		{
			name:     "stalled non-empty cursor keeps discussion omitted",
			maxPages: 5,
			pages: []tracker.Page[tracker.NativeComment]{
				{
					Items:      []tracker.NativeComment{{ID: "cmt-1", Body: "page 1"}},
					NextCursor: "cur-stuck",
				},
				{
					Items:      []tracker.NativeComment{{ID: "cmt-2", Body: "page 2"}},
					NextCursor: "cur-stuck",
				},
			},
			wantOmitted: true,
			wantCount:   2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recovery := tracker.NativeRecovery{
				Read: &tracker.NativeRecoveryRead{Omitted: []string{"discussion"}},
			}
			call := 0
			err := hydrateOmittedDiscussion(t.Context(), &recovery, tc.maxPages, func(_ context.Context, _ string) (tracker.Page[tracker.NativeComment], error) {
				page := tc.pages[call]
				call++
				return page, nil
			})
			if err != nil {
				t.Fatalf("hydrateOmittedDiscussion() error = %v", err)
			}
			if len(recovery.Discussion) != tc.wantCount {
				t.Fatalf("len(recovery.Discussion) = %d, want %d", len(recovery.Discussion), tc.wantCount)
			}
			gotOmitted := slices.Contains(recovery.Read.Omitted, "discussion")
			if gotOmitted != tc.wantOmitted {
				t.Fatalf("Read.Omitted contains discussion = %v, want %v (read=%+v)", gotOmitted, tc.wantOmitted, recovery.Read)
			}
			if tc.wantOmitted && !phaserecovery.OmitsFeedback(recovery.Read) {
				t.Fatalf("expected phaserecovery.OmitsFeedback to remain true on partial pagination")
			}
		})
	}
}
