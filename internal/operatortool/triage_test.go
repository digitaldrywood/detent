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

func TestDecodeUpdateTriageSession(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		raw        string
		wantErr    bool
		wantTitle  string
		wantStatus string
	}{
		{
			name:      "rename only",
			raw:       `{"project_id":"prj_1","session_id":"ts_1","title":"Renamed"}`,
			wantTitle: "Renamed",
		},
		{
			name:       "status only",
			raw:        `{"project_id":"prj_1","session_id":"ts_1","status":"archived"}`,
			wantStatus: "archived",
		},
		{
			name:       "title and status",
			raw:        `{"project_id":"prj_1","session_id":"ts_1","title":"Done Q4","status":"completed"}`,
			wantTitle:  "Done Q4",
			wantStatus: "completed",
		},
		{
			name:    "neither title nor status",
			raw:     `{"project_id":"prj_1","session_id":"ts_1"}`,
			wantErr: true,
		},
		{
			name:    "blank title",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","title":"   "}`,
			wantErr: true,
		},
		{
			name:    "invalid status",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","status":"deleted"}`,
			wantErr: true,
		},
		{
			name:    "blank session_id",
			raw:     `{"project_id":"prj_1","session_id":"   ","status":"active"}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeUpdateTriageSession(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("got (%q, %q), want (%q, %q)", got.Title, got.Status, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestDecodeUpdateTriageItemStage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		raw        string
		wantErr    bool
		wantAction string
		wantOrigin string
	}{
		{
			name:       "defaults action to none",
			raw:        `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1"}`,
			wantAction: "none",
		},
		{
			name:       "valid todo with priority and note",
			raw:        `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"todo","staged_priority":1,"staged_note":"Ready","decision_origin":"user_edited"}`,
			wantAction: "todo",
			wantOrigin: "user_edited",
		},
		{
			name:       "valid transfer",
			raw:        `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"transfer","staged_target_project_id":"prj_2"}`,
			wantAction: "transfer",
		},
		{
			name:    "transfer requires target project",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"transfer"}`,
			wantErr: true,
		},
		{
			name:    "invalid action",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"delete"}`,
			wantErr: true,
		},
		{
			name:    "invalid priority",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"todo","staged_priority":5}`,
			wantErr: true,
		},
		{
			name:    "invalid decision_origin",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"wi_1","staged_action":"todo","decision_origin":"bot"}`,
			wantErr: true,
		},
		{
			name:    "blank work_item_id",
			raw:     `{"project_id":"prj_1","session_id":"ts_1","work_item_id":"   ","staged_action":"todo"}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeUpdateTriageItemStage(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.StagedAction != tc.wantAction || got.DecisionOrigin != tc.wantOrigin {
				t.Fatalf("got (%q, %q), want (%q, %q)", got.StagedAction, got.DecisionOrigin, tc.wantAction, tc.wantOrigin)
			}
		})
	}
}

func TestDecodeClearTriageBucket(t *testing.T) {
	t.Parallel()
	got, err := DecodeClearTriageBucket(json.RawMessage(`{"project_id":"prj_1","session_id":"ts_1","bucket_key":"stale"}`))
	if err != nil {
		t.Fatalf("DecodeClearTriageBucket valid: %v", err)
	}
	if got.BucketKey != "stale" {
		t.Fatalf("bucket_key = %q, want stale", got.BucketKey)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "missing bucket_key", raw: `{"project_id":"prj_1","session_id":"ts_1"}`},
		{name: "blank bucket_key", raw: `{"project_id":"prj_1","session_id":"ts_1","bucket_key":"   "}`},
		{name: "blank session_id", raw: `{"project_id":"prj_1","session_id":"   ","bucket_key":"stale"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := DecodeClearTriageBucket(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestDecodeApplyTriageSession(t *testing.T) {
	t.Parallel()
	oversizedIDs := make([]string, MaxTriageApplyItems+1)
	for i := range oversizedIDs {
		oversizedIDs[i] = "wi_1"
	}
	oversizedRaw, err := json.Marshal(ApplyTriageSessionArguments{
		ProjectID:   "prj_1",
		RequestID:   "req_1",
		SessionID:   "ts_1",
		WorkItemIDs: oversizedIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		wantRev int64
	}{
		{
			name: "minimal valid",
			raw:  `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1"}`,
		},
		{
			name:    "integer revision and expected actions",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","bucket_key":"ready","work_item_ids":["wi_1"],"revisions":{"wi_1":3},"expected_actions":{"wi_1":"todo"}}`,
			wantRev: 3,
		},
		{
			name:    "string decimal revision normalized",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","revisions":{"wi_1":"7"},"expected_actions":{"wi_1":"cancel"}}`,
			wantRev: 7,
		},
		{
			name:    "zero revision rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","revisions":{"wi_1":0}}`,
			wantErr: true,
		},
		{
			name:    "invalid string revision rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","revisions":{"wi_1":"abc"}}`,
			wantErr: true,
		},
		{
			name:    "invalid expected_action rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","expected_actions":{"wi_1":"archive"}}`,
			wantErr: true,
		},
		{
			name:    "over 25 work_item_ids rejected",
			raw:     string(oversizedRaw),
			wantErr: true,
		},
		{
			name:    "missing request_id rejected",
			raw:     `{"project_id":"prj_1","session_id":"ts_1"}`,
			wantErr: true,
		},
		{
			name:    "blank bucket_key rejected",
			raw:     `{"project_id":"prj_1","request_id":"req_1","session_id":"ts_1","bucket_key":"   "}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeApplyTriageSession(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantRev != 0 && got.Revisions["wi_1"] != tc.wantRev {
				t.Fatalf("revisions[wi_1] = %d, want %d", got.Revisions["wi_1"], tc.wantRev)
			}
		})
	}
}

func TestDecodeAnalyzeTriageSession(t *testing.T) {
	t.Parallel()
	got, err := DecodeAnalyzeTriageSession(json.RawMessage(`{"project_id":"prj_1","session_id":"ts_1"}`))
	if err != nil {
		t.Fatalf("DecodeAnalyzeTriageSession defaults: %v", err)
	}
	if got.Scope != "all" || got.Limit != 25 {
		t.Fatalf("defaults = (%q, %d), want (all, 25)", got.Scope, got.Limit)
	}
	explicit, err := DecodeAnalyzeTriageSession(json.RawMessage(`{"project_id":"prj_1","session_id":"ts_1","scope":"p0_p1","limit":40,"focus":"Focus on bugs"}`))
	if err != nil {
		t.Fatalf("DecodeAnalyzeTriageSession explicit: %v", err)
	}
	if explicit.Scope != "p0_p1" || explicit.Limit != 40 || explicit.Focus != "Focus on bugs" {
		t.Fatalf("explicit = %+v", explicit)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "invalid scope", raw: `{"project_id":"prj_1","session_id":"ts_1","scope":"recent"}`},
		{name: "limit zero", raw: `{"project_id":"prj_1","session_id":"ts_1","limit":0}`},
		{name: "limit over 50", raw: `{"project_id":"prj_1","session_id":"ts_1","limit":51}`},
		{name: "blank session_id", raw: `{"project_id":"prj_1","session_id":"   "}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := DecodeAnalyzeTriageSession(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
