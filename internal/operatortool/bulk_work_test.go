package operatortool

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestDecodeBulkMoveItems(t *testing.T) {
	t.Parallel()
	manyItems := func(count int) string {
		items := make([]string, count)
		for i := range count {
			items[i] = fmt.Sprintf(`{"identifier":"wi_%d","expected_revision":"1"}`, i+1)
		}
		return strings.Join(items, ",")
	}
	tests := []struct {
		name      string
		raw       string
		wantErr   string
		wantCount int
		wantState string
		wantNote  string
	}{
		{
			name:      "shared default target_state and reason_detail",
			raw:       `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","reason_detail":"Triage promotion","items":[{"identifier":"wi_1","expected_revision":"1"},{"identifier":"wi_2","expected_revision":2,"target_state":"Cancelled","reason_detail":"Duplicate"}]}`,
			wantCount: 2,
			wantState: "Todo",
			wantNote:  "Triage promotion",
		},
		{
			name:    "empty items rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","items":[]}`,
			wantErr: "items: must contain at least 1 items",
		},
		{
			name:    "exceeds 50 item cap",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","items":[` + manyItems(MaxBulkItems+1) + `]}`,
			wantErr: "items: must contain at most 50 items",
		},
		{
			name:      "exactly 50 items allowed",
			raw:       `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","items":[` + manyItems(MaxBulkItems) + `]}`,
			wantCount: MaxBulkItems,
			wantState: "Todo",
		},
		{
			name:    "missing target_state both top-level and item",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1"}]}`,
			wantErr: "items[0].target_state: is required",
		},
		{
			name:    "zero revision rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","items":[{"identifier":"wi_1","expected_revision":0}]}`,
			wantErr: "items[0].expected_revision: must be a positive int64 integer",
		},
		{
			name:    "blank identifier rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","items":[{"identifier":"   ","expected_revision":"1"}]}`,
			wantErr: "items[0].identifier: must not be blank",
		},
		{
			name:    "status block in reason_detail rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","reason_detail":"` + "```detent-status\\nstatus: blocked\\n```" + `","items":[{"identifier":"wi_1","expected_revision":"1"}]}`,
			wantErr: "reason_detail: must be plain text without a status block",
		},
		{
			name:    "payload exceeds 64 KiB cap",
			raw:     `{"project_id":"proj_1","request_id":"req_1","target_state":"Todo","reason_detail":"` + strings.Repeat("x", MaxArgumentBytes) + `","items":[{"identifier":"wi_1","expected_revision":"1"}]}`,
			wantErr: fmt.Sprintf("arguments: must not exceed %d bytes", MaxArgumentBytes),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeBulkMoveItems(json.RawMessage(tc.raw))
			if tc.wantErr != "" {
				var reqErr *RequestError
				if !errors.As(err, &reqErr) || reqErr.Code != "invalid_request" || reqErr.Message != tc.wantErr {
					t.Fatalf("error = %v, want invalid_request %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got.Items) != tc.wantCount {
				t.Fatalf("len(Items) = %d, want %d", len(got.Items), tc.wantCount)
			}
			if got.Items[0].TargetState != tc.wantState {
				t.Fatalf("Items[0].TargetState = %q, want %q", got.Items[0].TargetState, tc.wantState)
			}
			if got.Items[0].ReasonDetail != tc.wantNote {
				t.Fatalf("Items[0].ReasonDetail = %q, want %q", got.Items[0].ReasonDetail, tc.wantNote)
			}
		})
	}
}

func TestDecodeBulkEditItems(t *testing.T) {
	t.Parallel()
	manyItems := func(count int) string {
		items := make([]string, count)
		for i := range count {
			items[i] = fmt.Sprintf(`{"identifier":"wi_%d","expected_revision":"1","priority":1}`, i+1)
		}
		return strings.Join(items, ",")
	}
	tests := []struct {
		name      string
		raw       string
		wantErr   string
		wantCount int
	}{
		{
			name:      "mixed metadata and label operations",
			raw:       `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1","labels":["triage"],"priority":0,"assignees":["alice"],"type":"bug","title":"Updated","body":"Body"},{"identifier":"wi_2","expected_revision":2,"add_labels":["p1"],"remove_labels":["stale"]}]}`,
			wantCount: 2,
		},
		{
			name:    "empty items rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[]}`,
			wantErr: "items: must contain at least 1 items",
		},
		{
			name:    "exceeds 50 item cap",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[` + manyItems(MaxBulkItems+1) + `]}`,
			wantErr: "items: must contain at most 50 items",
		},
		{
			name:    "labels combined with add_labels rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1","labels":["a"],"add_labels":["b"]}]}`,
			wantErr: "items[0].labels: cannot be combined with add_labels or remove_labels",
		},
		{
			name:    "no edit fields rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1"}]}`,
			wantErr: "items[0]: at least one field is required",
		},
		{
			name:    "blank add_label rejected",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1","add_labels":[" "]}]}`,
			wantErr: "items[0].add_labels[0]: must not be blank",
		},
		{
			name:    "payload exceeds 64 KiB cap",
			raw:     `{"project_id":"proj_1","request_id":"req_1","items":[{"identifier":"wi_1","expected_revision":"1","body":"` + strings.Repeat("a", MaxArgumentBytes) + `"}]}`,
			wantErr: fmt.Sprintf("arguments: must not exceed %d bytes", MaxArgumentBytes),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeBulkEditItems(json.RawMessage(tc.raw))
			if tc.wantErr != "" {
				var reqErr *RequestError
				if !errors.As(err, &reqErr) || reqErr.Code != "invalid_request" || reqErr.Message != tc.wantErr {
					t.Fatalf("error = %v, want invalid_request %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got.Items) != tc.wantCount {
				t.Fatalf("len(Items) = %d, want %d", len(got.Items), tc.wantCount)
			}
		})
	}
}
