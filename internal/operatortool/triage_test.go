package operatortool

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeCreateTriageSession(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		raw        string
		wantErr    bool
		wantTitle  string
		wantSource string
	}{
		{
			name:       "defaults",
			raw:        `{"project_id":"prj_1","request_id":"req_1"}`,
			wantTitle:  "Backlog Triage",
			wantSource: "local_ai",
		},
		{
			name:       "explicit fields",
			raw:        `{"project_id":"prj_1","request_id":"req_1","title":"Q1 Cleanup","source_kind":"luna"}`,
			wantTitle:  "Q1 Cleanup",
			wantSource: "luna",
		},
		{
			name:    "invalid source_kind",
			raw:     `{"project_id":"prj_1","request_id":"req_1","source_kind":"unknown"}`,
			wantErr: true,
		},
		{
			name:    "missing request_id",
			raw:     `{"project_id":"prj_1"}`,
			wantErr: true,
		},
		{
			name:    "blank project_id",
			raw:     `{"project_id":"   ","request_id":"req_1"}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeCreateTriageSession(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Title != tc.wantTitle || got.SourceKind != tc.wantSource {
				t.Fatalf("got (%q, %q), want (%q, %q)", got.Title, got.SourceKind, tc.wantTitle, tc.wantSource)
			}
		})
	}
}

func TestDecodeUpsertTriageItems(t *testing.T) {
	t.Parallel()
	oversized := make([]UpsertTriageItemTarget, MaxTriageUpsertItems+1)
	for i := range oversized {
		oversized[i] = UpsertTriageItemTarget{WorkItemID: "wi_1", BucketKey: "b", BucketLabel: "B"}
	}
	oversizedRaw, err := json.Marshal(UpsertTriageItemsArguments{
		ProjectID: "prj_1",
		RequestID: "req_1",
		SessionID: "ts_1",
		Items:     oversized,
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		wantRec string
	}{
		{
			name:    "valid default recommendation",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","items":[{"work_item_id":"wi_1","bucket_key":"bugs","bucket_label":"Bugs"}]}`,
			wantRec: "none",
		},
		{
			name:    "valid todo recommendation",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","items":[{"work_item_id":"wi_1","bucket_key":"ready","bucket_label":"Ready","ai_recommendation":"todo","ai_summary":"Clear scope","staged_priority":1}]}`,
			wantRec: "todo",
		},
		{
			name:    "transfer requires target project",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","items":[{"work_item_id":"wi_1","bucket_key":"move","bucket_label":"Move","ai_recommendation":"transfer"}]}`,
			wantErr: true,
		},
		{
			name:    "empty items rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","items":[]}`,
			wantErr: true,
		},
		{
			name:    "over 50 items rejected",
			raw:     string(oversizedRaw),
			wantErr: true,
		},
		{
			name:    "invalid priority rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","items":[{"work_item_id":"wi_1","bucket_key":"b","bucket_label":"B","staged_priority":4}]}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeUpsertTriageItems(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Items[0].AIRecommendation != tc.wantRec {
				t.Fatalf("recommendation = %q, want %q", got.Items[0].AIRecommendation, tc.wantRec)
			}
		})
	}
}

func TestDecodeGetAndListTriageSessions(t *testing.T) {
	t.Parallel()
	getGot, err := DecodeGetTriageSession(json.RawMessage(`{"project_id":"prj_1","session_id":"ts_1"}`))
	if err != nil {
		t.Fatalf("DecodeGetTriageSession valid: %v", err)
	}
	if getGot.Limit != MaxTriageItemsPageLimit {
		t.Fatalf("default get limit = %d, want %d", getGot.Limit, MaxTriageItemsPageLimit)
	}
	paged, err := DecodeGetTriageSession(json.RawMessage(`{"project_id":"prj_1","session_id":"ts_1","bucket_key":"ready","limit":25,"cursor":"abc123"}`))
	if err != nil {
		t.Fatalf("DecodeGetTriageSession paged: %v", err)
	}
	if paged.BucketKey != "ready" || paged.Limit != 25 || paged.Cursor != "abc123" {
		t.Fatalf("paged = %+v", paged)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "blank session_id", raw: `{"project_id":"prj_1","session_id":"   "}`},
		{name: "blank bucket_key", raw: `{"project_id":"prj_1","session_id":"ts_1","bucket_key":"   "}`},
		{name: "blank cursor", raw: `{"project_id":"prj_1","session_id":"ts_1","cursor":"   "}`},
		{name: "limit zero", raw: `{"project_id":"prj_1","session_id":"ts_1","limit":0}`},
		{name: "limit over max", raw: `{"project_id":"prj_1","session_id":"ts_1","limit":51}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := DecodeGetTriageSession(json.RawMessage(tc.raw)); err == nil || !strings.Contains(err.Error(), "invalid_request") {
				t.Fatalf("DecodeGetTriageSession(%s) = %v, want invalid_request", tc.name, err)
			}
		})
	}
	got, err := DecodeListTriageSessions(json.RawMessage(`{"project_id":"prj_1"}`))
	if err != nil {
		t.Fatalf("DecodeListTriageSessions valid: %v", err)
	}
	if got.Limit != MaxTriageListLimit {
		t.Fatalf("default limit = %d, want %d", got.Limit, MaxTriageListLimit)
	}
	if _, err := DecodeListTriageSessions(json.RawMessage(`{"project_id":"prj_1","status":"invalid"}`)); err == nil {
		t.Fatal("expected error for invalid status")
	}
}
