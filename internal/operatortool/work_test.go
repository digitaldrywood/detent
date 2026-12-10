package operatortool

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestFileIssueArguments(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
		valid        bool
	}{
		{"ordinary", `"title":"Title","description":"Body"`, true},
		{"bug type", `"title":"Title","type":"bug"`, true},
		{"change request type", `"title":"Title","type":"change_request"`, true},
		{"unknown type", `"title":"Title","type":"question"`, false},
		{"null type", `"title":"Title","type":null`, false},
		{"report context full", `"title":"Title","report_context":{"url":"https://app.example.test/x","app_build":"v1","browser":"Chrome 130","os":"macOS 15","viewport":"1440x900","captured_at":"2026-10-13T12:00:00Z"}`, true},
		{"report context partial", `"title":"Title","report_context":{"browser":"Chrome 130"}`, true},
		{"report context bounded url", `"title":"Title","report_context":{"url":"` + strings.Repeat("u", 2048) + `"}`, true},
		{"report context oversized url", `"title":"Title","report_context":{"url":"` + strings.Repeat("secret", 342) + `"}`, false},
		{"report context oversized field", `"title":"Title","report_context":{"browser":"` + strings.Repeat("secret", 43) + `"}`, false},
		{"report context unknown key", `"title":"Title","report_context":{"browser":"Chrome","cookies":"secret"}`, false},
		{"report context control character", `"title":"Title","report_context":{"os":"secret\nline"}`, false},
		{"report context bidi override", `"title":"Title","report_context":{"browser":"Chrome \u202Esecret"}`, false},
		{"report context non-string", `"title":"Title","report_context":{"viewport":1440}`, false},
		{"report context not object", `"title":"Title","report_context":"secret"`, false},
		{"null context", `"title":"Title","report_context":null`, false},
		{"linked only", `"github_issue_url":"github.com/owner/repo/issues/1"`, true},
		{"linked priority", `"github_issue_url":"github.com/owner/repo/issues/1","priority":4`, true},
		{"native empty body", `"title":"Title"`, true},
		{"native full title", `"title":"` + strings.Repeat("x", 500) + `"`, true},
		{"native oversized title", `"title":"` + strings.Repeat("x", 501) + `"`, false},
		{"missing title", `"description":"Body"`, false},
		{"blank link", `"github_issue_url":" "`, false},
		{"null link", `"github_issue_url":null`, false},
		{"credential URL", `"github_issue_url":"https://user:secret@github.com/owner/repo/issues/1"`, false},
		{"PR instead of issue", `"github_issue_url":"https://github.com/owner/repo/pull/1"`, false},
		{"oversized link", `"github_issue_url":"` + strings.Repeat("x", 2049) + `"`, false},
		{"wrong priority scale", `"title":"Title","description":"Body","priority":0`, false},
		{"challenge token only", `"title":"Title","challenge_token":"dup_abc"`, true},
		{"challenge token empty not duplicate", `"title":"Title","challenge_token":"dup_abc","not_duplicate_of":[]`, true},
		{"challenge token with not duplicate and related", `"title":"Title","challenge_token":"dup_abc","not_duplicate_of":[1,2],"related_to":[2]`, true},
		{"challenge token with related only", `"title":"Title","challenge_token":"dup_abc","related_to":[1]`, true},
		{"not duplicate without challenge token", `"title":"Title","not_duplicate_of":[1]`, false},
		{"related without challenge token", `"title":"Title","related_to":[1]`, false},
		{"related non-positive", `"title":"Title","challenge_token":"dup_abc","related_to":[0]`, false},
		{"related oversized", `"title":"Title","challenge_token":"dup_abc","related_to":[1,2,3,4,5,6]`, false},
		{"forged approval", `"title":"Title","description":"Body","confirm":true`, false},
		{"forged authority", `"github_issue_url":"github.com/owner/repo/issues/1","organization_id":"other"`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeFileIssue(json.RawMessage(`{"project_id":"project",` + tt.fields + `}`))
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%t error=%v", tt.valid, err)
			}
			var refusal *RequestError
			if !tt.valid && strings.HasPrefix(tt.name, "report context") && (!errors.As(err, &refusal) || refusal.Code != "invalid_request" || strings.Contains(refusal.Message, "secret")) {
				t.Fatalf("report_context refusal=%v", err)
			}
		})
	}
}

// Direct callers must not smuggle authority, another command's fields, or
// unbounded content past a schema that was only used during discovery.
func TestWorkArgumentsDirectCallBounds(t *testing.T) {
	for _, tt := range []struct {
		name, tool, fields string
		valid              bool
	}{
		{"reported issue comment", AddComment, `"body":"` + strings.Repeat("Discuss `approval` at /chat/approval. ", 25) + `","target":"issue"`, true},
		{"ordinary comment", AddComment, `"body":"hello"`, true},
		{"PR comment", AddComment, `"body":"hello","target":"pr","repository":"owner/repo","pull_request":1`, true},
		{"missing PR ownership", AddComment, `"body":"hello","target":"pr"`, false},
		{"irrelevant PR target", AddComment, `"body":"hello","repository":"owner/repo"`, false},
		{"forged approval", AddComment, `"body":"hello","confirm":true`, false},
		{"forged YOLO", AddComment, `"body":"hello","yolo":true`, false},
		{"field from another command", AddComment, `"body":"hello","labels":[]`, false},
		{"null comment", AddComment, `"body":null`, false},
		{"oversized comment", AddComment, `"body":"` + strings.Repeat("x", 32769) + `"`, false},
		{"verified fix", VerifyFix, `"result":"verified"`, true},
		{"not fixed with comment", VerifyFix, `"result":"not_fixed","comment":"Still broken","expected_revision":"3"`, true},
		{"not fixed needs a comment", VerifyFix, `"result":"not_fixed"`, false},
		{"not fixed blank comment", VerifyFix, `"result":"not_fixed","comment":"  "`, false},
		{"unknown verification result", VerifyFix, `"result":"maybe"`, false},
		{"type-only edit", EditItem, `"type":"change_request","expected_revision":"1"`, true},
		{"invalid type edit", EditItem, `"type":"question","expected_revision":"1"`, false},
		{"empty edit", EditItem, `"expected_revision":"1"`, false},
		{"revision required", EditItem, `"title":"title"`, false},
		{"zero revision", EditItem, `"title":"title","expected_revision":"0"`, false},
		{"invalid priority", EditItem, `"priority":4,"expected_revision":"1"`, false},
		{"numeric edit revision", EditItem, `"priority":0,"expected_revision":1`, true},
		{"ordinary edit", EditItem, `"priority":0,"expected_revision":"1"`, true},
		{"large body edit", EditItem, `"body":"` + strings.Repeat("x", 42917) + `","expected_revision":"1"`, true},
		{"oversized body edit", EditItem, `"body":"` + strings.Repeat("x", MaxArgumentBytes) + `","expected_revision":"1"`, false},
		{"escaped body exceeds argument limit", EditItem, `"body":"` + strings.Repeat(`\n`, 42917) + `","expected_revision":"1"`, false},
		{"transfer retained source", TransferItem, `"expected_revision":"1","version_id":"version","destination_runner_id":"runner"`, true},
		{"cancel recovery routing", TransferItem, `"expected_revision":"1","version_id":"version"`, true},
		{"transfer needs source identity", TransferItem, `"expected_revision":"1","destination_runner_id":"runner"`, false},
		{"transfer rejects forced bypass", TransferItem, `"expected_revision":"1","version_id":"version","force":true`, false},
		{"native full title", EditItem, `"title":"` + strings.Repeat("x", 500) + `","expected_revision":"1"`, true},
		{"native oversized title", EditItem, `"title":"` + strings.Repeat("x", 501) + `","expected_revision":"1"`, false},
		{"blank label", EditItem, `"labels":[" "],"expected_revision":"1"`, false},
		{"unknown dependency operation", SetDependency, `"related":"item","operation":"replace"`, false},
		{"invalid queue priority", SetQueuePriority, `"queue_scope":"work","state":"Todo","queue_priority":"highest"`, false},
		{"oversized read", ListComments, `"limit":201`, false},
		{"bounded read", ListComments, `"limit":1`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeWorkArguments(tt.tool, json.RawMessage(`{"project_id":"project","identifier":"item",`+tt.fields+`}`))
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%t error=%v", tt.valid, err)
			}
		})
	}
}

func TestWorkRevisionArguments(t *testing.T) {
	for _, tool := range []string{EditItem, SetDependency} {
		for _, test := range []struct {
			name, value string
			revision    int64
		}{
			{"integer", `1`, 1},
			{"integral float", `1.0`, 1},
			{"string", `"1"`, 1},
			{"exponent", `1e2`, 100},
			{"above float precision", `9007199254740993`, 9007199254740993},
			{"maximum integer", `9223372036854775807`, math.MaxInt64},
			{"maximum integral float", `9223372036854775807.0`, math.MaxInt64},
			{"zero", `0`, 0},
			{"negative", `-1`, 0},
			{"fraction", `1.5`, 0},
			{"small fraction", `1.00000000000000000001`, 0},
			{"invalid string", `"x"`, 0},
			{"overflow integer", `9223372036854775808`, 0},
			{"overflow string", `"9223372036854775808"`, 0},
			{"overflow exponent", `1e1000000000`, 0},
			{"underflow exponent", `1e-1000000000`, 0},
			{"null", `null`, 0},
			{"boolean", `true`, 0},
		} {
			t.Run(tool+"/"+test.name, func(t *testing.T) {
				fields := `"title":"Edited"`
				if tool == SetDependency {
					fields = `"related":"blocker","operation":"add"`
				}
				request, err := DecodeWorkArguments(tool, json.RawMessage(`{"project_id":"project","identifier":"item",`+fields+`,"expected_revision":`+test.value+`}`))
				if test.revision == 0 {
					if !errors.Is(err, ErrInvalidArguments) {
						t.Fatalf("error=%v, want invalid arguments", err)
					}
				} else if err != nil || request.ExpectedRevision != test.revision {
					t.Fatalf("revision=%d error=%v, want %d", request.ExpectedRevision, err, test.revision)
				}
			})
		}
	}
}

func TestNativeMoveItemArguments(t *testing.T) {
	for _, test := range []struct {
		name, fields string
		valid        bool
		revision     int64
	}{
		{"configured state", `"target_state":"Ready","expected_revision":"2"`, true, 2},
		{"response revision", `"target_state":"Ready","expected_revision":"1"`, true, 1},
		{"maximum revision", `"target_state":"Ready","expected_revision":"9223372036854775807"`, true, math.MaxInt64},
		{"numeric revision", `"target_state":"Ready","expected_revision":1`, false, 0},
		{"overflow revision", `"target_state":"Ready","expected_revision":"9223372036854775808"`, false, 0},
		{"negative revision", `"target_state":"Ready","expected_revision":"-1"`, false, 0},
		{"signed revision", `"target_state":"Ready","expected_revision":"+1"`, false, 0},
		{"fractional revision", `"target_state":"Ready","expected_revision":"1.5"`, false, 0},
		{"nondecimal revision", `"target_state":"Ready","expected_revision":"1e2"`, false, 0},
		{"blank revision", `"target_state":"Ready","expected_revision":""`, false, 0},
		{"padded revision", `"target_state":"Ready","expected_revision":" 1 "`, false, 0},
		{"leading zero", `"target_state":"Ready","expected_revision":"01"`, false, 0},
		{"null revision", `"target_state":"Ready","expected_revision":null`, false, 0},
		{"missing revision", `"target_state":"Ready"`, false, 0},
		{"zero revision", `"target_state":"Ready","expected_revision":"0"`, false, 0},
		{"blank state", `"target_state":" ","expected_revision":"2"`, false, 0},
		{"oversized state", `"target_state":"` + strings.Repeat("x", 257) + `","expected_revision":"2"`, false, 0},
		{"forged approval", `"target_state":"Ready","expected_revision":"2","confirm":true`, false, 0},
		{"forged fence", `"target_state":"Ready","expected_revision":"2","fencing_token":12`, false, 0},
		{"forged reason", `"target_state":"Ready","expected_revision":"2","reason":"worker_progress"`, false, 0},
		{"reason detail", `"target_state":"Ready","expected_revision":"2","reason_detail":"Needs a human on a Mac"`, true, 2},
		{"oversized reason detail", `"target_state":"Ready","expected_revision":"2","reason_detail":"` + strings.Repeat("x", 8193) + `"`, false, 0},
		{"status block reason detail", `"target_state":"Ready","expected_revision":"2","reason_detail":"` + "```detent-status\\nstatus: blocked\\n```" + `"`, false, 0},
		{"null field", `"target_state":null,"expected_revision":"2"`, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := DecodeNativeMoveItem(json.RawMessage(`{"project_id":"project","request_id":"move","identifier":"item",` + test.fields + `}`))
			if (err == nil) != test.valid {
				t.Fatalf("valid=%t error=%v", test.valid, err)
			}
			if err == nil && request.ExpectedRevision != test.revision {
				t.Fatalf("revision=%d want=%d", request.ExpectedRevision, test.revision)
			}
		})
	}
}

func TestToolArgumentValidationDetails(t *testing.T) {
	for _, test := range []struct {
		name, tool, raw, message string
	}{
		{"move missing revision", MoveItem, `{"project_id":"detent","request_id":"move","identifier":"295","target_state":"Done"}`, "expected_revision: is required"},
		{"move rejected revision", MoveItem, `{"project_id":"detent","request_id":"move","identifier":"329","target_state":"Todo","expected_revision":"0"}`, "expected_revision: must match pattern ^[1-9][0-9]*$"},
		{"comment missing body", AddComment, `{"project_id":"detent","identifier":"259"}`, "body: is required"},
		{"comment rejected target", AddComment, `{"project_id":"detent","identifier":"259","body":"hello","target":"other"}`, "target: must be one of: issue, pr"},
		{"comment rejected body", AddComment, `{"project_id":"detent","identifier":"259","body":"` + strings.Repeat("x", 32769) + `"}`, "body: must not exceed 32768 bytes"},
		{"comment blank body", AddComment, `{"project_id":"detent","identifier":"259","body":" "}`, "body: must not be blank"},
		{"comment missing PR repository", AddComment, `{"project_id":"detent","identifier":"259","body":"hello","target":"pr","pull_request":1}`, "repository: is required when target is pr"},
		{"comment missing PR number", AddComment, `{"project_id":"detent","identifier":"259","body":"hello","target":"pr","repository":"owner/repo"}`, "pull_request: is required when target is pr"},
		{"comment irrelevant PR repository", AddComment, `{"project_id":"detent","identifier":"259","body":"hello","target":"issue","repository":"owner/repo"}`, "repository: is only allowed when target is pr"},
		{"comment unknown field", AddComment, `{"project_id":"detent","identifier":"259","body":"hello","confirm":true}`, "confirm: is not an allowed field"},
		{"comment wrong body type", AddComment, `{"project_id":"detent","identifier":"259","body":123}`, "body: must have type string"},
		{"comment null body", AddComment, `{"project_id":"detent","identifier":"259","body":null}`, "body: must be a string"},
		{"edit missing revision", EditItem, `{"project_id":"detent","identifier":"259","title":"title"}`, "expected_revision: is required"},
		{"edit rejected label", EditItem, `{"project_id":"detent","identifier":"259","expected_revision":"1","labels":[""]}`, "labels[0]: must contain at least 1 characters"},
		{"edit rejected blank assignee", EditItem, `{"project_id":"detent","identifier":"259","expected_revision":"1","assignees":[" "]}`, "assignees[0]: must not be blank"},
		{"comments rejected limit", ListComments, `{"project_id":"detent","identifier":"259","limit":201}`, "limit: must be at most 200"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			if test.tool == MoveItem {
				_, err = DecodeNativeMoveItem(json.RawMessage(test.raw))
			} else {
				_, err = DecodeWorkArguments(test.tool, json.RawMessage(test.raw))
			}
			var detail *RequestError
			if !errors.Is(err, ErrInvalidArguments) || !errors.As(err, &detail) {
				t.Fatalf("error = %v, want structured invalid arguments", err)
			}
			if detail.Code != "invalid_request" || detail.Message != test.message {
				t.Fatalf("detail = %+v, want invalid_request with %q", detail, test.message)
			}
		})
	}
}

func TestWorkAndFileIssueAssignees(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		raw       string
		wantCount int
		wantErr   bool
	}{
		{name: "edit assigns human owner", raw: `{"project_id":"prj_example","identifier":"wi_1","expected_revision":"2","assignees":["alice@example.com"]}`, wantCount: 1},
		{name: "edit clears assignees", raw: `{"project_id":"prj_example","identifier":"wi_1","expected_revision":"2","assignees":[]}`, wantCount: 0},
		{name: "edit rejects blank assignee", raw: `{"project_id":"prj_example","identifier":"wi_1","expected_revision":"2","assignees":[" "]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := DecodeWorkArguments(EditItem, json.RawMessage(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("DecodeWorkArguments() err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && (req.Assignees == nil || len(*req.Assignees) != tc.wantCount) {
				t.Fatalf("Assignees = %v, want len %d", req.Assignees, tc.wantCount)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		raw       string
		wantCount int
		wantErr   bool
	}{
		{name: "file_issue with assignee", raw: `{"project_id":"prj_example","title":"Manual task","assignees":["alice@example.com"]}`, wantCount: 1},
		{name: "file_issue rejects blank assignee", raw: `{"project_id":"prj_example","title":"Manual task","assignees":[" "]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := DecodeFileIssue(json.RawMessage(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("DecodeFileIssue() err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && len(req.Assignees) != tc.wantCount {
				t.Fatalf("Assignees = %v, want len %d", req.Assignees, tc.wantCount)
			}
		})
	}
}
