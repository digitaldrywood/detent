package operatortool

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestDecodeWaitForChangesArguments(t *testing.T) {
	many := make([]string, MaxWaitWorkItems+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"wi_%d"`, i)
	}
	manyRunners := make([]string, MaxWaitRunners+1)
	for i := range manyRunners {
		manyRunners[i] = fmt.Sprintf(`"runner_%d"`, i)
	}
	tests := []struct {
		name string
		raw  string
		ok   bool
	}{
		{name: "minimal valid", raw: `{"project_id":"prj_example","work_item_ids":["wi_a","wi_b"]}`, ok: true},
		{name: "with cursor and zero timeout", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"cursor":"tok.sig","timeout_seconds":0}`, ok: true},
		{name: "with after_sequence and max timeout", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"after_sequence":42,"timeout_seconds":30}`, ok: true},
		{name: "minimal valid runners", raw: `{"runner_ids":["runner_a","runner_b"]}`, ok: true},
		{name: "runners with cursor and timeout", raw: `{"runner_ids":["runner_a"],"cursor":"tok.sig","timeout_seconds":0}`, ok: true},
		{name: "runners reject project_id", raw: `{"project_id":"prj_example","runner_ids":["runner_a"]}`, ok: false},
		{name: "runners reject after_sequence", raw: `{"runner_ids":["runner_a"],"after_sequence":1}`, ok: false},
		{name: "cannot mix work_item_ids and runner_ids", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"runner_ids":["runner_a"]}`, ok: false},
		{name: "empty runner_ids", raw: `{"runner_ids":[]}`, ok: false},
		{name: "too many runner_ids", raw: `{"runner_ids":[` + strings.Join(manyRunners, ",") + `]}`, ok: false},
		{name: "duplicate runner_ids", raw: `{"runner_ids":["runner_a","runner_a"]}`, ok: false},
		{name: "empty runner_id entry", raw: `{"runner_ids":[""]}`, ok: false},
		{name: "path in runner_id", raw: `{"runner_ids":["runner/a"]}`, ok: false},
		{name: "neither work_item_ids nor runner_ids", raw: `{"project_id":"prj_example"}`, ok: false},
		{name: "missing project_id", raw: `{"work_item_ids":["wi_a"]}`, ok: false},
		{name: "path in project_id", raw: `{"project_id":"prj/a","work_item_ids":["wi_a"]}`, ok: false},
		{name: "empty work_item_ids", raw: `{"project_id":"prj_example","work_item_ids":[]}`, ok: false},
		{name: "too many work_item_ids", raw: `{"project_id":"prj_example","work_item_ids":[` + strings.Join(many, ",") + `]}`, ok: false},
		{name: "duplicate work_item_ids", raw: `{"project_id":"prj_example","work_item_ids":["wi_a","wi_a"]}`, ok: false},
		{name: "empty work_item_id entry", raw: `{"project_id":"prj_example","work_item_ids":[""]}`, ok: false},
		{name: "path in work_item_id", raw: `{"project_id":"prj_example","work_item_ids":["wi_a/b"]}`, ok: false},
		{name: "cursor and after_sequence conflict", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"cursor":"tok.sig","after_sequence":1}`, ok: false},
		{name: "negative after_sequence", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"after_sequence":-1}`, ok: false},
		{name: "negative timeout", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"timeout_seconds":-1}`, ok: false},
		{name: "timeout above maximum", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"timeout_seconds":31}`, ok: false},
		{name: "unknown field", raw: `{"project_id":"prj_example","work_item_ids":["wi_a"],"extra":true}`, ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeWaitForChangesArguments(json.RawMessage(tc.raw))
			if tc.ok && err != nil {
				t.Fatalf("DecodeWaitForChangesArguments(%s) error = %v", tc.raw, err)
			}
			if !tc.ok && !errors.Is(err, ErrInvalidArguments) {
				t.Fatalf("DecodeWaitForChangesArguments(%s) error = %v, want ErrInvalidArguments", tc.raw, err)
			}
		})
	}
}
