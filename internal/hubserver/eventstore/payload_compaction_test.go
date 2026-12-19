package eventstore

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSummarizeObservation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, runtime string
		want          map[string]string
		unchanged     bool
	}{
		{name: "no runtime", unchanged: true},
		{name: "runtime without activity or validation", runtime: `{"phase":"implementation","phases":[],"heartbeat_at":"2026-01-01T00:00:00Z"}`, want: map[string]string{"phase": `"implementation"`}},
		{name: "activity only", runtime: `{"phase":"validation","activity":{"session_id":7,"coverage_notes":["partial"],"spans":[{"id":"edit"}]}}`,
			want: map[string]string{"activity": `{"coverage_notes":["partial","activity_spans_omitted_read_with_board_session_history"],"session_id":7,"spans":[]}`}},
		{name: "validation only", runtime: `{"phase":"validation","validation":{"command":"go test","exit_code":2,"output":"failed","findings":[{"id":"f"}],"evidence":{"log":"x"}}}`,
			want: map[string]string{"validation": `{"command":"go test","exit_code":2,"output":"","output_truncated":true}`}},
		{name: "pipeline adds to dropped count", runtime: `{"phase":"validation","pipeline":[{"stage":"a"},{"stage":"b"}],"pipeline_dropped":3}`, want: map[string]string{"pipeline_dropped": "5", "pipeline": ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			run := `{"attempt_id":"attempt","run_id":"run","lease_id":"lease","fencing_token":"4","sequence":"9","future_field":{"kept":true}`
			if test.runtime != "" {
				run += `,"runtime":` + test.runtime
			}
			raw := []byte(`{"id":"event","type":"run.observed","data":{"run":` + run + `}},"_hub_usage_v1":{"attempt_id":"attempt"}}`)
			compact, err := summarizeObservation(raw)
			if err != nil {
				t.Fatal(err)
			}
			if test.unchanged {
				if string(compact) != string(raw) {
					t.Fatalf("summary changed a payload without runtime: %s", compact)
				}
				return
			}
			var envelope struct {
				Usage json.RawMessage `json:"_hub_usage_v1"`
				Data  struct {
					Run map[string]json.RawMessage `json:"run"`
				} `json:"data"`
			}
			if err := json.Unmarshal(compact, &envelope); err != nil {
				t.Fatal(err)
			}
			if string(envelope.Usage) != `{"attempt_id":"attempt"}` || string(envelope.Data.Run["future_field"]) != `{"kept":true}` || string(envelope.Data.Run["fencing_token"]) != `"4"` || string(envelope.Data.Run["sequence"]) != `"9"` {
				t.Fatalf("summary lost the usage envelope or run identity: %s", compact)
			}
			var runtime map[string]json.RawMessage
			if err := json.Unmarshal(envelope.Data.Run["runtime"], &runtime); err != nil {
				t.Fatal(err)
			}
			for field, want := range test.want {
				if got := string(runtime[field]); got != want {
					t.Fatalf("%s=%s, want %s", field, got, want)
				}
			}
			if strings.Contains(string(compact), `"findings"`) || strings.Contains(string(compact), `"edit"`) {
				t.Fatalf("summary kept detail: %s", compact)
			}
		})
	}
	if _, err := summarizeObservation([]byte(`{"data":{"run":{"runtime":{"activity":"broken"}}}}`)); err == nil {
		t.Fatal("summary accepted a malformed activity profile")
	}
}
