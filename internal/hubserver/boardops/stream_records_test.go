package boardops

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type streamSnapshotRepo struct {
	tenantstore.Repository
	reader *streamSnapshotReader
}

func (r streamSnapshotRepo) ReadTenantSnapshot(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(r.reader)
}

type streamSnapshotReader struct {
	tenantstore.Reader
	project    corestore.Project
	sequence   viewstore.BoardSequence
	deltas     []viewstore.BoardDelta
	modelCalls int
}

func (r *streamSnapshotReader) Project(_ context.Context, _ tracker.ProjectID) (corestore.Project, error) {
	return r.project, nil
}

func (r *streamSnapshotReader) BoardAccessRevisions(_ context.Context, _, _ string) ([3]int64, error) {
	return [3]int64{1, 1, 1}, nil
}

func (r *streamSnapshotReader) AccessCredential(_ context.Context, id string) (accessstore.Credential, error) {
	return accessstore.Credential{ID: id, Scope: "operator", ProjectAccess: "all"}, nil
}

func (r *streamSnapshotReader) BoardSequence(_ context.Context, _ tracker.ProjectID) (viewstore.BoardSequence, error) {
	return r.sequence, nil
}

func (r *streamSnapshotReader) BoardDeltas(_ context.Context, _ tracker.ProjectID, _ int64, _ int) ([]viewstore.BoardDelta, error) {
	return r.deltas, nil
}

func (r *streamSnapshotReader) BoardModelPages(_ context.Context, _ viewstore.BoardSelection, _ *viewstore.BoardSelection, _ accessstore.Authority) (viewstore.BoardModelPage, error) {
	r.modelCalls++
	return viewstore.BoardModelPage{}, nil
}

func TestDashboardBoardRecordPageSkipsBoardModelPages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		initial      bool
		subSeq       int64
		head         int64
		deltas       []viewstore.BoardDelta
		wantMore     bool
		wantGap      bool
		wantFrameSeq int64
	}{
		{
			name:         "initial frame caught up",
			initial:      true,
			subSeq:       5,
			head:         5,
			wantMore:     false,
			wantGap:      false,
			wantFrameSeq: 5,
		},
		{
			name:         "non-card delta advances with more pending",
			initial:      false,
			subSeq:       5,
			head:         7,
			deltas:       []viewstore.BoardDelta{{Sequence: 6, Topic: "summary"}},
			wantMore:     true,
			wantGap:      false,
			wantFrameSeq: 6,
		},
		{
			name:         "sequence behind replay floor reports gap",
			initial:      false,
			subSeq:       1,
			head:         10,
			wantMore:     false,
			wantGap:      true,
			wantFrameSeq: 10,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &streamSnapshotReader{
				project:  corestore.Project{ID: "prj_example", Slug: "example-project", Profile: "native"},
				sequence: viewstore.BoardSequence{Sequence: test.head, ReplayFloor: 2},
				deltas:   test.deltas,
			}
			service := New(Deps{
				TenantRepository: streamSnapshotRepo{reader: reader},
				AuthorizeAccessScope: func(_ context.Context, _ accessstore.Reader, _ hubscope.NativeScope, _ bool) error {
					return nil
				},
				AccessAuthority: func(_ hubscope.NativeScope, _ bool) accessstore.Authority {
					return accessstore.Authority{CredentialID: "cred_example"}
				},
				ReadableOrganizationSlug: func(_ context.Context) (string, error) {
					return "example-org", nil
				},
			})
			var enqueued string
			sub := &StreamSubscription{
				PageSize: 10,
				Sequence: test.subSeq,
				Initial:  test.initial,
				Enqueue: func(_ int64, _ string, data string) bool {
					enqueued = data
					return true
				},
			}
			more, err := service.DashboardBoardRecordPage(t.Context(), sub, hubscope.NativeScope{Organization: "org_example", Project: "prj_example"})
			if err != nil {
				t.Fatalf("DashboardBoardRecordPage error: %v", err)
			}
			if reader.modelCalls != 0 {
				t.Fatalf("BoardModelPages called %d times, want 0", reader.modelCalls)
			}
			if more != test.wantMore {
				t.Fatalf("more = %t, want %t", more, test.wantMore)
			}
			var frame tracker.NativeBoardFrame
			if err := json.Unmarshal([]byte(enqueued), &frame); err != nil {
				t.Fatalf("unmarshal frame: %v", err)
			}
			if !frame.CountsIndependent || frame.Gap != test.wantGap || frame.Sequence != test.wantFrameSeq {
				t.Fatalf("frame = %+v, want counts_independent=true gap=%t seq=%d", frame, test.wantGap, test.wantFrameSeq)
			}
		})
	}
}
