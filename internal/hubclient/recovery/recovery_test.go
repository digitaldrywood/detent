package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubReader struct {
	detail    tracker.NativeRecovery
	detailErr error
	headers   http.Header
	pages     map[string]tracker.NativeRecoveryPage
	pageErr   error
}

func (s *stubReader) Detail(_ context.Context, _ tracker.NativeWorkItemID, header http.Header) (tracker.NativeRecovery, error) {
	s.headers = header
	return s.detail, s.detailErr
}

func (s *stubReader) Evidence(_ context.Context, _ tracker.NativeWorkItemID, cursor string) (tracker.NativeRecoveryPage, error) {
	if s.pageErr != nil {
		return tracker.NativeRecoveryPage{}, s.pageErr
	}
	page, ok := s.pages[cursor]
	if !ok {
		return tracker.NativeRecoveryPage{}, errors.New("missing page")
	}
	return page, nil
}

func TestActiveAttempt(t *testing.T) {
	t.Parallel()
	lease := tracker.NativeLease{ID: "lease_1", FencingToken: 7}
	id := &tracker.NativeExecutionIdentity{Backend: "codex"}
	tests := []struct {
		name     string
		attempts []tracker.NativeAttempt
		wantID   string
		wantOK   bool
	}{
		{
			name: "matches running attempt with lease and fencing token",
			attempts: []tracker.NativeAttempt{
				{NativeRunData: tracker.NativeRunData{AttemptID: "a1", LeaseID: "lease_1", FencingToken: 6, Identity: id}, Status: "running"},
				{NativeRunData: tracker.NativeRunData{AttemptID: "a2", LeaseID: "lease_1", FencingToken: 7, Identity: id}, Status: "completed"},
				{NativeRunData: tracker.NativeRunData{AttemptID: "a3", LeaseID: "lease_1", FencingToken: 7, Identity: id}, Status: "running"},
			},
			wantID: "a3",
			wantOK: true,
		},
		{
			name: "matches interrupted attempt",
			attempts: []tracker.NativeAttempt{
				{NativeRunData: tracker.NativeRunData{AttemptID: "a4", LeaseID: "lease_1", FencingToken: 7, Identity: id}, Status: "interrupted"},
			},
			wantID: "a4",
			wantOK: true,
		},
		{
			name: "skips attempt without identity",
			attempts: []tracker.NativeAttempt{
				{NativeRunData: tracker.NativeRunData{AttemptID: "a5", LeaseID: "lease_1", FencingToken: 7}, Status: "running"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ActiveAttempt(tt.attempts, lease)
			if ok != tt.wantOK || got.AttemptID != tt.wantID {
				t.Fatalf("ActiveAttempt() = (%q, %v), want (%q, %v)", got.AttemptID, ok, tt.wantID, tt.wantOK)
			}
		})
	}
}

func TestLoadAndRestoreIssueBody(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal("restored issue body content")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	split := len(raw) / 2

	t.Run("restores multi-fragment body and sends bounded headers", func(t *testing.T) {
		t.Parallel()
		reader := &stubReader{
			detail: tracker.NativeRecovery{
				Issue: tracker.NativeIssue{
					NativeReference: tracker.NativeReference{
						OrganizationID: "org_1",
						ProjectID:      "prj_1",
						WorkItemID:     "item_1",
						Revision:       3,
					},
				},
				Read: &tracker.NativeRecoveryRead{
					IssueBody: &tracker.NativeRecoveryBodyRead{
						Cursor:     "c1",
						SHA256:     digest,
						TotalBytes: int64(len(raw)),
					},
				},
			},
			pages: map[string]tracker.NativeRecoveryPage{
				"c1": {Section: "issue_body", RecordID: "item_1", NativeReference: tracker.NativeReference{Revision: 3}, SHA256: digest, TotalBytes: int64(len(raw)), Offset: 0, Data: raw[:split], NextCursor: "c2"},
				"c2": {Section: "issue_body", RecordID: "item_1", NativeReference: tracker.NativeReference{Revision: 3}, SHA256: digest, TotalBytes: int64(len(raw)), Offset: int64(split), Data: raw[split:]},
			},
		}
		got, err := Load(t.Context(), reader, "org_1", "prj_1", "item_1")
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if got.Issue.Body != "restored issue body content" {
			t.Fatalf("body = %q", got.Issue.Body)
		}
		if reader.headers.Get("X-Detent-Recovery-Detail") != "full" || reader.headers.Get("X-Detent-Recovery-Projection") != "bounded" || reader.headers.Get("X-Detent-Recovery-Body") != "fragments" {
			t.Fatalf("headers = %v", reader.headers)
		}
	})

	t.Run("rejects wrong scope, continuation, omitted body, and bad digest", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			reader *stubReader
			want   string
		}{
			{
				name:   "continuation present",
				reader: &stubReader{detail: tracker.NativeRecovery{Continuation: &tracker.NativeRecoveryPage{}}},
				want:   "unbounded detail continuation",
			},
			{
				name:   "wrong project scope",
				reader: &stubReader{detail: tracker.NativeRecovery{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org_1", ProjectID: "prj_other", WorkItemID: "item_1"}}}},
				want:   "scoped work item is missing",
			},
			{
				name: "omitted body without reference",
				reader: &stubReader{detail: tracker.NativeRecovery{
					Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org_1", ProjectID: "prj_1", WorkItemID: "item_1"}},
					Read:  &tracker.NativeRecoveryRead{Omitted: []string{"issue.body"}},
				}},
				want: "required issue body reference is missing",
			},
			{
				name: "non-advancing cursor",
				reader: &stubReader{
					detail: tracker.NativeRecovery{
						Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org_1", ProjectID: "prj_1", WorkItemID: "item_1", Revision: 1}},
						Read:  &tracker.NativeRecoveryRead{IssueBody: &tracker.NativeRecoveryBodyRead{Cursor: "c1", SHA256: digest, TotalBytes: int64(len(raw))}},
					},
					pages: map[string]tracker.NativeRecoveryPage{
						"c1": {Section: "issue_body", RecordID: "item_1", NativeReference: tracker.NativeReference{Revision: 1}, SHA256: digest, TotalBytes: int64(len(raw)), Offset: 0, Data: raw[:split], NextCursor: "c1"},
					},
				},
				want: "did not advance",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := Load(t.Context(), tc.reader, "org_1", "prj_1", "item_1")
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Load() error = %v, want substring %q", err, tc.want)
				}
			})
		}
	})
}
