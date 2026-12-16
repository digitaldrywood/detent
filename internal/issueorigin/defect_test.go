package issueorigin

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDefectFingerprint(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		body string
		key  string
	}{
		{"test output", "--- FAIL: TestJourney (0.01s)\nFAIL example/hub 0.02s", "go-test:example/hub:TestJourney"},
		{"scheduled test", "Problem: `go-test:example/hub:TestJourney`", "go-test:example/hub:TestJourney"},
		{"subtest output", "--- FAIL: TestJourney (0.01s)\n    --- FAIL: TestJourney/floor (0.01s)\nFAIL example/hub 0.02s", "go-test:example/hub:TestJourney/floor"},
		{"goose panic", "panic: goose: duplicate version 20261006023000 detected:", "goose:duplicate-version:20261006023000"},
		{"migration check", "duplicate migration version 20261006023000: left.sql and right.go", "goose:duplicate-version:20261006023000"},
		{"different version", "duplicate migration version 20261006023001", "goose:duplicate-version:20261006023001"},
		{"different package", "--- FAIL: TestJourney (0.01s)\nFAIL example/other 0.02s", "go-test:example/other:TestJourney"},
		{"unqualified test", "--- FAIL: TestJourney (0.01s)", ""},
		{"test mention", "TestJourney should cover this feature", ""},
		{"multiple packages", "--- FAIL: TestJourney (0.01s)\nFAIL example/hub\nFAIL example/other", ""},
		{"compiler diagnostic", "internal/hub/pool.go:23:4: undefined: capacity", "go-diagnostic:internal/hub/pool.go:undefined: capacity"},
		{"compiler diagnostic moved", "internal/hub/pool.go:31:2: undefined: capacity", "go-diagnostic:internal/hub/pool.go:undefined: capacity"},
		{"scheduled compiler diagnostic", "Problem: `go-diagnostic:internal/hub/pool.go:23:4:undefined: capacity`", "go-diagnostic:internal/hub/pool.go:undefined: capacity"},
		{"lint diagnostic", "internal/one.go:12:3: unused value (staticcheck)", "go-diagnostic:internal/one.go:unused value (staticcheck)"},
		{"gosec diagnostic", "[internal/one.go:12] - (G104 (CWE-703): Errors unhandled.)", "go-diagnostic:internal/one.go:G104 (CWE-703): Errors unhandled."},
		{"assertion without qualified test", "one_test.go:12: expected result missing", ""},
		{"absolute compiler path", "/tool/cache/hub.go:23:4: undefined: capacity", ""},
		{"instance failure", "backend startup failed: protocol handshake error", ""},
		{"fingerprint cannot supply diagnostic", Stamp("Unknown failure", Origin{Kind: "worker", Fingerprint: "duplicate migration version 20261006023000"}), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := ""
			if test.key != "" {
				want = Fingerprint(test.key)
			}
			if got := DefectFingerprint(test.body); got != want {
				t.Fatalf("fingerprint = %q, want %q", got, want)
			}
		})
	}
}

func TestDefectKeysSubtestFiltering(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		body string
		want []string
	}{
		{
			name: "nested subtest suppresses all ancestors",
			body: strings.Join([]string{
				"--- FAIL: TestJourney (0.01s)",
				"    --- FAIL: TestJourney/sub (0.01s)",
				"        --- FAIL: TestJourney/sub/leaf (0.01s)",
				"FAIL example/hub 0.02s",
			}, "\n"),
			want: []string{"go-test:example/hub:TestJourney/sub/leaf"},
		},
		{
			name: "punctuation sibling between parent and subtest still suppresses parent",
			body: strings.Join([]string{
				"--- FAIL: TestJourney (0.01s)",
				"--- FAIL: TestJourney-1 (0.01s)",
				"--- FAIL: TestJourney.2 (0.01s)",
				"    --- FAIL: TestJourney/floor (0.01s)",
				"FAIL example/hub 0.02s",
			}, "\n"),
			want: []string{
				"go-test:example/hub:TestJourney-1",
				"go-test:example/hub:TestJourney.2",
				"go-test:example/hub:TestJourney/floor",
			},
		},
		{
			name: "non-slash prefix is not treated as parent",
			body: strings.Join([]string{
				"--- FAIL: TestJourney (0.01s)",
				"--- FAIL: TestJourneyExtra (0.01s)",
				"FAIL example/hub 0.02s",
			}, "\n"),
			want: []string{
				"go-test:example/hub:TestJourney",
				"go-test:example/hub:TestJourneyExtra",
			},
		},
		{
			name: "duplicate lines deduplicated before filtering",
			body: strings.Join([]string{
				"--- FAIL: TestJourney (0.01s)",
				"--- FAIL: TestJourney (0.02s)",
				"    --- FAIL: TestJourney/floor (0.01s)",
				"    --- FAIL: TestJourney/floor (0.02s)",
				"FAIL example/hub 0.02s",
			}, "\n"),
			want: []string{"go-test:example/hub:TestJourney/floor"},
		},
		{
			name: "uppercase and unicode whitespace in package and test match Fingerprint",
			body: strings.Join([]string{
				"--- FAIL: TestMixedCase\u00a0Part (0.01s)",
				"FAIL Example/\u00a0Hub\u00a0 0.02s",
			}, "\n"),
			want: []string{"go-test:Example/\u00a0Hub\u00a0:TestMixedCase\u00a0Part"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := make([]string, len(test.want))
			for i, key := range test.want {
				want[i] = Fingerprint(key)
			}
			slices.Sort(want)
			if got := DefectKeys(test.body); !slices.Equal(got, want) {
				t.Fatalf("DefectKeys = %v, want %v", got, want)
			}
		})
	}
}

func TestSameDefect(t *testing.T) {
	t.Parallel()
	subtestBody := "--- FAIL: TestJourney (0.01s)\n    --- FAIL: TestJourney/floor (0.01s)\nFAIL example/hub 0.02s"
	subtestKey := Fingerprint("go-test:example/hub:TestJourney/floor")
	diagBody := "internal/hub/pool.go:23:4: undefined: capacity"
	otherDiagBody := "internal/hub/other.go:10:2: undefined: missing"

	for _, test := range []struct {
		name     string
		previous string
		incoming string
		want     bool
	}{
		{
			name:     "unstamped previous",
			previous: subtestBody,
			incoming: Stamp(subtestBody, Origin{Kind: "worker", Fingerprint: "fp-a"}),
			want:     false,
		},
		{
			name:     "matching origin fingerprint",
			previous: Stamp("body one", Origin{Kind: "routine", Fingerprint: "fp-same"}),
			incoming: Stamp("body two", Origin{Kind: "audit", Fingerprint: "fp-same"}),
			want:     true,
		},
		{
			name:     "non-worker kinds do not match by body defect alone",
			previous: Stamp(subtestBody, Origin{Kind: "routine", Fingerprint: "fp-a"}),
			incoming: Stamp(subtestBody, Origin{Kind: "audit", Fingerprint: "fp-b"}),
			want:     false,
		},
		{
			name:     "worker incoming matches previous origin via defect key",
			previous: Stamp("scheduled report", Origin{Kind: "routine", Fingerprint: subtestKey}),
			incoming: Stamp(subtestBody, Origin{Kind: "worker", Fingerprint: "fp-worker"}),
			want:     true,
		},
		{
			name:     "worker previous matches incoming origin via defect key",
			previous: Stamp(subtestBody, Origin{Kind: "worker", Fingerprint: "fp-worker"}),
			incoming: Stamp("scheduled report", Origin{Kind: "routine", Fingerprint: subtestKey}),
			want:     true,
		},
		{
			name:     "worker matches via shared body defect key",
			previous: Stamp(diagBody+"\n"+subtestBody, Origin{Kind: "routine", Fingerprint: "fp-a"}),
			incoming: Stamp(otherDiagBody+"\n"+subtestBody, Origin{Kind: "worker", Fingerprint: "fp-b"}),
			want:     true,
		},
		{
			name:     "worker disjoint defects do not match",
			previous: Stamp(diagBody, Origin{Kind: "worker", Fingerprint: "fp-a"}),
			incoming: Stamp(otherDiagBody, Origin{Kind: "worker", Fingerprint: "fp-b"}),
			want:     false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := SameDefect(test.previous, test.incoming); got != test.want {
				t.Fatalf("SameDefect = %t, want %t", got, test.want)
			}
		})
	}
}

func TestDefectLargeInput(t *testing.T) {
	t.Parallel()

	t.Run("ten thousand failed test lines", func(t *testing.T) {
		var body strings.Builder
		const groups = 2500
		for i := range groups {
			fmt.Fprintf(&body, "--- FAIL: TestCase%04d (0.01s)\n", i)
			fmt.Fprintf(&body, "--- FAIL: TestCase%04d-1 (0.01s)\n", i)
			fmt.Fprintf(&body, "    --- FAIL: TestCase%04d/sub (0.01s)\n", i)
			fmt.Fprintf(&body, "        --- FAIL: TestCase%04d/sub/leaf (0.01s)\n", i)
		}
		body.WriteString("FAIL example/hub 1.00s\n")

		keys := DefectKeys(body.String())
		wantCount := groups * 2
		if len(keys) != wantCount {
			t.Fatalf("len(DefectKeys) = %d, want %d", len(keys), wantCount)
		}
		if slices.Contains(keys, Fingerprint("go-test:example/hub:TestCase0000")) {
			t.Fatalf("parent test key should be suppressed")
		}
		if slices.Contains(keys, Fingerprint("go-test:example/hub:TestCase0000/sub")) {
			t.Fatalf("intermediate subtest key should be suppressed")
		}
		if !slices.Contains(keys, Fingerprint("go-test:example/hub:TestCase0000-1")) {
			t.Fatalf("hyphenated sibling key missing")
		}
		if !slices.Contains(keys, Fingerprint("go-test:example/hub:TestCase0000/sub/leaf")) {
			t.Fatalf("leaf subtest key missing")
		}
	})

	t.Run("thousands of diagnostics in SameDefect", func(t *testing.T) {
		const entries = 3000
		var previous, disjoint, matching strings.Builder
		for i := range entries {
			fmt.Fprintf(&previous, "internal/pkg/prev_%04d.go:10:2: undefined: prev%d\n", i, i)
			fmt.Fprintf(&disjoint, "internal/pkg/next_%04d.go:10:2: undefined: next%d\n", i, i)
			fmt.Fprintf(&matching, "internal/pkg/next_%04d.go:10:2: undefined: next%d\n", i, i)
		}
		fmt.Fprintf(&matching, "internal/pkg/prev_%04d.go:99:1: undefined: prev%d\n", entries-1, entries-1)

		prevStamped := Stamp(previous.String(), Origin{Kind: "worker", Fingerprint: "fp-prev"})
		disjointStamped := Stamp(disjoint.String(), Origin{Kind: "worker", Fingerprint: "fp-disjoint"})
		matchStamped := Stamp(matching.String(), Origin{Kind: "worker", Fingerprint: "fp-match"})

		if SameDefect(prevStamped, disjointStamped) {
			t.Fatalf("SameDefect(disjoint) = true, want false")
		}
		if !SameDefect(prevStamped, matchStamped) {
			t.Fatalf("SameDefect(matching) = false, want true")
		}
	})
}

func TestDefectLargePackageAllocation(t *testing.T) {
	largePkg := "example/" + strings.Repeat("A", 128<<10)
	const testCount = 6200
	var body strings.Builder
	body.Grow(256 << 10)
	body.WriteString("FAIL ")
	body.WriteString(largePkg)
	body.WriteString(" 1.00s\n")
	for i := range testCount {
		fmt.Fprintf(&body, "--- FAIL: TestCase%04d (0.01s)\n", i)
	}
	input := body.String()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	keys := DefectKeys(input)
	runtime.ReadMemStats(&after)

	if len(keys) != testCount {
		t.Fatalf("len(DefectKeys) = %d, want %d", len(keys), testCount)
	}
	firstKey := Fingerprint("go-test:" + largePkg + ":TestCase0000")
	lastKey := Fingerprint("go-test:" + largePkg + fmt.Sprintf(":TestCase%04d", testCount-1))
	if !slices.Contains(keys, firstKey) {
		t.Fatalf("first test key missing")
	}
	if !slices.Contains(keys, lastKey) {
		t.Fatalf("last test key missing")
	}
	const maxAllocBytes = 32 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAllocBytes {
		t.Fatalf("DefectKeys allocated %d bytes for 128 KiB package across %d tests, want <= %d", allocated, testCount, maxAllocBytes)
	}
}
