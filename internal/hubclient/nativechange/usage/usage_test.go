package usage

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMerge(t *testing.T) {
	t.Parallel()
	codex := tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 100, CachedInput: 60, Output: 20, CostEstimate: 0.01, Currency: "USD"}
	claude := tracker.NativeUsage{Provider: "claude", Model: "claude-opus-5", Input: 40, CachedInput: 10, Output: 5, CostEstimate: 0.02, Currency: "USD"}
	paid := int64(1000)
	doubled := int64(2000)
	paidEntry := codex
	paidEntry.BillingMode, paidEntry.ReportedCostMicros, paidEntry.CostSource = "metered", &paid, "runner_report"
	paidTotal := paidEntry
	paidTotal.Input, paidTotal.CachedInput, paidTotal.Output, paidTotal.CostEstimate, paidTotal.ReportedCostMicros = 200, 120, 40, 0.02, &doubled
	incomplete := paidTotal
	incomplete.BillingMode, incomplete.ReportedCostMicros, incomplete.CostSource, incomplete.CostCoverage = "unknown", &paid, "runner_report", "partial"
	observed := codex
	observed.SourceID, observed.UsageKind, observed.Revision = "session_42", "incremental", 1
	grown := observed
	grown.Input, grown.Output, grown.Revision = 150, 30, 2
	started := tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Currency: "USD", SourceID: "session_42", UsageKind: "incremental", Revision: 1}
	cases := []struct {
		name     string
		existing []tracker.NativeUsage
		entry    tracker.NativeUsage
		want     []tracker.NativeUsage
	}{
		{name: "witnessed zero usage retains the session", entry: started, want: []tracker.NativeUsage{started}},
		{name: "zero usage replay retains one session", existing: []tracker.NativeUsage{started}, entry: started, want: []tracker.NativeUsage{started}},
		{name: "later tokens replace the zero session", existing: []tracker.NativeUsage{started}, entry: observed, want: []tracker.NativeUsage{observed}},
		{name: "stable observation replay never doubles tokens", existing: []tracker.NativeUsage{observed}, entry: observed, want: []tracker.NativeUsage{observed}},
		{name: "later observation replaces cumulative totals", existing: []tracker.NativeUsage{observed}, entry: grown, want: []tracker.NativeUsage{grown}},
		{name: "older observation cannot lose accepted totals", existing: []tracker.NativeUsage{grown}, entry: observed, want: []tracker.NativeUsage{grown}},
		{name: "reported turn costs accumulate separately", existing: []tracker.NativeUsage{paidEntry}, entry: paidEntry, want: []tracker.NativeUsage{paidTotal}},
		{name: "missing mode and partial cost cannot claim a paid attempt total", existing: []tracker.NativeUsage{paidEntry}, entry: codex, want: []tracker.NativeUsage{incomplete}},
		{name: "first entry", entry: codex, want: []tracker.NativeUsage{codex}},
		{
			name:     "same provider and model adds up",
			existing: []tracker.NativeUsage{codex},
			entry:    codex,
			want: []tracker.NativeUsage{{
				Provider: "codex", Model: "gpt-6-astra", Input: 200, CachedInput: 120, Output: 40,
				CostEstimate: 0.02, Currency: "USD",
			}},
		},
		{
			name:     "another model is its own entry",
			existing: []tracker.NativeUsage{codex},
			entry:    claude,
			want:     []tracker.NativeUsage{codex, claude},
		},
		{
			name:     "a turn that spent nothing is dropped",
			existing: []tracker.NativeUsage{codex},
			entry:    tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra"},
			want:     []tracker.NativeUsage{codex},
		},
		{name: "nothing at all stays nothing", entry: tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := Merge(test.existing, test.entry)
			if len(got) != len(test.want) {
				t.Fatalf("Merge() = %+v, want %+v", got, test.want)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], test.want[i]) {
					t.Fatalf("Merge()[%d] = %+v, want %+v", i, got[i], test.want[i])
				}
			}
		})
	}
}

func TestCorrectUnsourced(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 16, 21, 34, 0, 0, time.UTC)
	session := tracker.NativeUsage{Provider: "codex", Model: "gpt-6.1-sol", Input: 1000, CachedInput: 600, Output: 50, CostEstimate: 1.5, Currency: "USD", SourceID: "session_201", UsageKind: "incremental", Revision: 25, From: start, To: start.Add(3 * time.Minute), ReportedAt: start.Add(3 * time.Minute)}
	audit := session
	audit.SourceID, audit.Revision, audit.From, audit.To, audit.ReportedAt = "session_202_chunk_0", 4, start.Add(5*time.Minute), start.Add(9*time.Minute), start.Add(9*time.Minute)
	attribution := tracker.NativeUsage{Provider: "codex", Model: "gpt-6.1-sol", Input: 70, CachedInput: 30, Output: 5, CostEstimate: 0.25, Currency: "USD"}
	nested := tracker.NativeUsage{Provider: "codex", Model: "gpt-6.1-sol", Input: 70, CachedInput: 30, Output: 5, CostEstimate: 0.25, Currency: "USD", SourceID: "text_7", UsageKind: "incremental", Revision: 1, From: start.Add(time.Minute), To: start.Add(2 * time.Minute), ReportedAt: start.Add(2 * time.Minute)}
	progress := tracker.NativeUsage{Provider: "codex", Model: "provider_default", Input: 40, Output: 2, CostEstimate: 0.1, Currency: "USD"}
	euro := attribution
	euro.Currency = "EUR"
	corrected := session
	corrected.Input, corrected.CachedInput, corrected.Output, corrected.CostEstimate, corrected.Revision = 1070, 630, 55, 1.75, 25+43
	latest := audit
	latest.Input, latest.CachedInput, latest.Output, latest.CostEstimate, latest.Revision = 1070, 630, 55, 1.75, 4+43
	cases := []struct {
		name  string
		usage []tracker.NativeUsage
		want  []tracker.NativeUsage
	}{
		{name: "unsourced turn folds into the session of its model", usage: []tracker.NativeUsage{session, attribution}, want: []tracker.NativeUsage{corrected}},
		{name: "overlapping sourced text turn folds into the containing session", usage: []tracker.NativeUsage{session, nested}, want: []tracker.NativeUsage{corrected}},
		{name: "non-overlapping sourced turns stay separate", usage: []tracker.NativeUsage{session, audit}, want: []tracker.NativeUsage{session, audit}},
		{name: "order of reports does not matter", usage: []tracker.NativeUsage{attribution, session}, want: []tracker.NativeUsage{corrected}},
		{name: "the latest source of the model is corrected", usage: []tracker.NativeUsage{session, audit, attribution}, want: []tracker.NativeUsage{session, latest}},
		{name: "another model keeps its own attempt row", usage: []tracker.NativeUsage{session, progress}, want: []tracker.NativeUsage{session, progress}},
		{name: "unsourced usage without a session is unchanged", usage: []tracker.NativeUsage{attribution}, want: []tracker.NativeUsage{attribution}},
		{name: "another currency is never combined", usage: []tracker.NativeUsage{session, euro}, want: []tracker.NativeUsage{session, euro}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			before := slices.Clone(test.usage)
			got := CorrectUnsourced(test.usage, 43)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("CorrectUnsourced() = %+v, want %+v", got, test.want)
			}
			if !reflect.DeepEqual(test.usage, before) {
				t.Fatalf("CorrectUnsourced() changed its input to %+v", test.usage)
			}
		})
	}
}

func TestMergeDoesNotAliasTheCaller(t *testing.T) {
	t.Parallel()
	entry := tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 100, Output: 10}
	first := Merge(nil, entry)
	if first == nil {
		t.Fatal("Merge(nil, entry) returned no total")
	}
	snapshot := first
	second := Merge(first, entry)
	if second == nil {
		t.Fatal("Merge(first, entry) returned no total")
	}
	if snapshot[0].Input != 100 {
		t.Fatalf("the earlier total changed to %d, want 100", snapshot[0].Input)
	}
	if second[0].Input != 200 {
		t.Fatalf("the new total = %d, want 200", second[0].Input)
	}
}
