package operatortool

import (
	"encoding/json"
	"testing"
)

func TestStorageWarningDecoration(t *testing.T) {
	t.Parallel()
	warning := json.RawMessage(`{"message":"Storage is 95% full"}`)
	decorated := `{"data":{"id":"example"},"storage_warning":{"message":"Storage is 95% full"}}`
	for _, test := range []struct {
		name, original, replacement string
		limit                       int
		want                        string
	}{
		{"decorates an object", ``, `{"data":{"id":"example"}}`, 1024, decorated},
		{"leaves a result that would exceed its limit", ``, `{"data":{"id":"example"}}`, len(decorated) - 1, `{"data":{"id":"example"}}`},
		{"fits exactly at the limit", ``, `{"data":{"id":"example"}}`, len(decorated), decorated},
		{"leaves a non-object result", ``, `["example"]`, 1024, `["example"]`},
		{"carries the warning into a rewritten result", decorated, `{"data":{"id":"example"}}`, 1024, decorated},
		{"carries nothing when the original had no warning", `{"data":{"id":"other"}}`, `{"data":{"id":"example"}}`, 1024, `{"data":{"id":"example"}}`},
		{"carries nothing from an unreadable original", `not json`, `{"data":{"id":"example"}}`, 1024, `{"data":{"id":"example"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var got json.RawMessage
			if test.original == "" {
				got = WithStorageWarning(json.RawMessage(test.replacement), warning, test.limit)
			} else {
				got = CarryStorageWarning(json.RawMessage(test.original), json.RawMessage(test.replacement), test.limit)
			}
			if string(got) != test.want {
				t.Fatalf("result=%s, want %s", got, test.want)
			}
		})
	}
}
