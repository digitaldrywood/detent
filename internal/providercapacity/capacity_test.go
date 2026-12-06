package providercapacity

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testReport() Report {
	return Report{Provider: "openai", Backend: "codex", AccountAlias: "work", SharedAccountAlias: "team", Models: []string{"sol"}, MaxConcurrent: 2, Availability: "available", ObservedAt: time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)}
}

func TestReportObservation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, state, want string
		age, reset        time.Duration
	}{
		{"available", "available", "available", 0, 0},
		{"unknown", "unknown", "unknown", 0, 0},
		{"exhausted", "exhausted", "exhausted", time.Second, time.Minute},
		{"stale available", "available", "unknown", MaxAge, 0},
		{"stale exhausted", "exhausted", "unknown", MaxAge, time.Hour},
		{"future observation", "available", "unknown", -time.Second, 0},
		{"reset equality", "exhausted", "unknown", time.Minute, time.Minute},
		{"reset past", "available", "unknown", time.Minute, time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := testReport()
			r.Availability = test.state
			if test.reset != 0 {
				r.ResetAt = r.ObservedAt.Add(test.reset)
			}
			if got := r.State(r.ObservedAt.Add(test.age)); got != test.want {
				t.Fatalf("state = %s, want %s", got, test.want)
			}
		})
	}
}

func TestReportValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*Report)
	}{
		{"provider", func(r *Report) { r.Provider = "account@example.com" }},
		{"backend", func(r *Report) { r.Backend = "two words" }},
		{"account", func(r *Report) { r.AccountAlias = "email@example.com" }},
		{"shared account", func(r *Report) { r.SharedAccountAlias = strings.Repeat("a", 65) }},
		{"negative concurrency", func(r *Report) { r.MaxConcurrent = -1 }},
		{"oversized concurrency", func(r *Report) { r.MaxConcurrent = 10001 }},
		{"missing models", func(r *Report) { r.Models = nil }},
		{"too many models", func(r *Report) { r.Models = make([]string, 129) }},
		{"invalid model", func(r *Report) { r.Models = []string{"raw prompt"} }},
		{"billing", func(r *Report) { r.Billing = "private-value" }},
		{"availability", func(r *Report) { r.Availability = "unlimited" }},
		{"missing observation", func(r *Report) { r.ObservedAt = time.Time{} }},
		{"reset before observation", func(r *Report) { r.ResetAt = r.ObservedAt.Add(-time.Second) }},
		{"detail for an unreported model", func(r *Report) { r.ModelDetails = []ModelDetail{{ID: "astra"}} }},
		{"detail with an invalid identifier", func(r *Report) {
			r.Models = append(r.Models, "raw prompt")
			r.ModelDetails = []ModelDetail{{ID: "raw prompt"}}
		}},
		{"two details for one model", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol"}, {ID: "sol"}}
		}},
		{"more details than models", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol"}, {ID: "sol"}}
		}},
		{"detail label carrying prose", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", Label: strings.Repeat("a", 129)}}
		}},
		{"detail provider that is not a token", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", Provider: "two words"}}
		}},
		{"too many reasoning efforts", func(r *Report) {
			efforts := make([]string, 17)
			for index := range efforts {
				efforts[index] = "effort" + string(rune('a'+index))
			}
			r.ModelDetails = []ModelDetail{{ID: "sol", ReasoningEfforts: efforts}}
		}},
		{"repeated reasoning effort", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", ReasoningEfforts: []string{"low", "low"}}}
		}},
		{"reasoning effort that is not a token", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", ReasoningEfforts: []string{"as much as you like"}}}
		}},
		{"default effort outside the ladder", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", ReasoningEfforts: []string{"low"}, DefaultReasoningEffort: "max"}}
		}},
		{"default effort that is not a token without a ladder", func(r *Report) {
			r.ModelDetails = []ModelDetail{{ID: "sol", DefaultReasoningEffort: "as much as you like"}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := testReport()
			test.change(&r)
			if Validate([]Report{r}) == nil {
				t.Fatal("accepted invalid report")
			}
		})
	}
	for _, details := range [][]ModelDetail{
		nil,
		{{ID: "sol", DefaultReasoningEffort: "high"}},
		{{ID: "sol", ReasoningEfforts: []string{"low", "high"}, DefaultReasoningEffort: "high"}},
	} {
		r := testReport()
		r.ModelDetails = details
		if err := Validate([]Report{r}); err != nil {
			t.Fatalf("Validate(%+v) error = %v", details, err)
		}
	}
	for _, reports := range [][]Report{{testReport(), testReport()}, make([]Report, 33)} {
		if Validate(reports) == nil {
			t.Fatal("accepted duplicate or excessive backends")
		}
	}
	detailed := testReport()
	detailed.ModelDetails = []ModelDetail{{
		ID: "sol", Label: "Sol", Provider: "openai", Default: true,
		ReasoningEfforts: []string{"low", "high"}, DefaultReasoningEffort: "high", Legacy: true,
	}}
	if err := Validate([]Report{detailed}); err != nil {
		t.Fatalf("rejected a well-formed detail: %v", err)
	}
}

// TestReportModelDetail covers the lookup the hub uses to publish a model's
// ladder, and the answer a report that carries no detail gives.
func TestReportModelDetail(t *testing.T) {
	t.Parallel()
	bare := testReport()
	if _, ok := bare.Detail("sol"); ok {
		t.Fatal("a report with no detail claimed to have some")
	}
	detailed := testReport()
	detailed.Models = []string{"sol", "astra"}
	detailed.ModelDetails = []ModelDetail{{ID: "astra", Label: "Astra", ReasoningEfforts: []string{"low", "max"}}}
	for _, test := range []struct {
		name, model string
		wantOK      bool
		wantLabel   string
	}{
		{name: "described model", model: "astra", wantOK: true, wantLabel: "Astra"},
		{name: "reported model with no detail", model: "sol"},
		{name: "model outside the report", model: "opus"},
	} {
		t.Run(test.name, func(t *testing.T) {
			detail, ok := detailed.Detail(test.model)
			if ok != test.wantOK || detail.Label != test.wantLabel {
				t.Fatalf("Detail(%q) = %#v, %t, want label %q and %t", test.model, detail, ok, test.wantLabel, test.wantOK)
			}
		})
	}
}

// TestLoadReportsAcceptsModelDetail proves a capacity file may carry the
// per-model detail, and that a file written before it existed still loads —
// the loader refuses unknown fields, so both halves matter.
func TestLoadReportsAcceptsModelDetail(t *testing.T) {
	t.Parallel()
	report := testReport()
	report.ModelDetails = []ModelDetail{{ID: "sol", ReasoningEfforts: []string{"low", "high"}, DefaultReasoningEffort: "low"}}
	raw, err := json.Marshal([]Report{report})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "capacity.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	detail, ok := loaded[0].Detail("sol")
	if !ok || detail.DefaultReasoningEffort != "low" || len(detail.ReasoningEfforts) != 2 {
		t.Fatalf("loaded detail = %#v, %t", detail, ok)
	}
}

func TestLoadReports(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal([]Report{testReport()})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, raw string
		valid     bool
	}{
		{"valid", string(raw), true},
		{"no account bound", strings.Replace(string(raw), "\"max_concurrent\":2", "\"max_concurrent\":0", 1), true},
		{"empty", "[]", false},
		{"null", "null", false},
		{"syntax", "[", false},
		{"trailing", string(raw) + " {}", false},
		{"secret field", strings.Replace(string(raw), "\"provider\":", "\"api_key\":\"private\",\"provider\":", 1), false},
		{"invalid bound", strings.Replace(string(raw), "\"max_concurrent\":2", "\"max_concurrent\":-1", 1), false},
		{"oversized", strings.Repeat(" ", 256*1024) + string(raw), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "reports.json")
			if err := os.WriteFile(path, []byte(test.raw), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if (err == nil) != test.valid {
				t.Fatalf("Load() = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("report error leaked input")
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestProviderCompatibility(t *testing.T) {
	t.Parallel()
	r := testReport()
	for _, test := range []struct {
		name             string
		report           Report
		requirement      Requirement
		valid, supported bool
	}{
		{"listed model on same backend", r, Requirement{Role: "code", Backend: "codex", Model: "sol"}, true, true},
		{"unlisted model on same backend", r, Requirement{Role: "plan", Backend: "codex", Model: "astra"}, true, true},
		{"non-catalog stage model on antigravity report", Report{Provider: "antigravity", Backend: "antigravity", AccountAlias: "work", Models: []string{"provider_default"}, Availability: "unknown", ObservedAt: r.ObservedAt}, Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"}, true, true},
		{"non-catalog stage model on claude report", Report{Provider: "anthropic", Backend: "claude", AccountAlias: "work", Models: []string{"provider_default"}, Availability: "unknown", ObservedAt: r.ObservedAt}, Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"}, true, true},
		{"different backend", r, Requirement{Role: "code", Backend: "claude", Model: "sol"}, true, false},
		{"empty requirement backend", r, Requirement{Role: "code", Backend: "", Model: "sol"}, false, false},
		{"empty report backend", Report{}, Requirement{Role: "code", Backend: "", Model: "sol"}, false, false},
		{"empty requirement model fails validation", r, Requirement{Role: "code", Backend: "codex", Model: ""}, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if (test.requirement.Validate() == nil) != test.valid || test.report.Supports(test.requirement) != test.supported {
				t.Fatalf("invalid compatibility: %+v", test)
			}
		})
	}
	if r.Pool() != "openai/shared/team" {
		t.Fatal(r.Pool())
	}
	r.SharedAccountAlias = ""
	if r.Pool() != "openai/unknown" {
		t.Fatal(r.Pool())
	}
	if got := (View{Report: r, State: "unknown", Reason: "stale"}).Summary(); !strings.Contains(got, "stale") || !strings.Contains(got, "0 / 2") {
		t.Fatal(got)
	}
}

func TestUsageWindowValidation(t *testing.T) {
	t.Parallel()
	now := testReport().ObservedAt
	percent := func(value float64) *float64 { return &value }
	for _, test := range []struct {
		name    string
		windows []UsageWindow
		valid   bool
	}{
		{"old runner", nil, true},
		{"unknown", []UsageWindow{{Kind: "five_hour"}}, true},
		{"zero", []UsageWindow{{Kind: "weekly", PercentUsed: percent(0), ObservedAt: now}}, true},
		{"full", []UsageWindow{{Kind: "five_hour", PercentUsed: percent(100), ObservedAt: now, ResetAt: now.Add(time.Hour)}}, true},
		{"stale", []UsageWindow{{Kind: "weekly", PercentUsed: percent(40), ObservedAt: now.Add(-time.Hour)}}, true},
		{"too many", make([]UsageWindow, MaxUsageWindows+1), false},
		{"unknown kind", []UsageWindow{{Kind: "account@example.com"}}, false},
		{"duplicate", []UsageWindow{{Kind: "weekly"}, {Kind: "weekly"}}, false},
		{"negative", []UsageWindow{{Kind: "weekly", PercentUsed: percent(-1), ObservedAt: now}}, false},
		{"over full", []UsageWindow{{Kind: "weekly", PercentUsed: percent(101), ObservedAt: now}}, false},
		{"NaN", []UsageWindow{{Kind: "weekly", PercentUsed: percent(math.NaN()), ObservedAt: now}}, false},
		{"infinity", []UsageWindow{{Kind: "weekly", PercentUsed: percent(math.Inf(1)), ObservedAt: now}}, false},
		{"unobserved percent", []UsageWindow{{Kind: "weekly", PercentUsed: percent(0)}}, false},
		{"unobserved reset", []UsageWindow{{Kind: "weekly", ResetAt: now}}, false},
		{"reset before observation", []UsageWindow{{Kind: "weekly", ObservedAt: now, ResetAt: now.Add(-time.Second)}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := testReport()
			report.UsageWindows = test.windows
			if err := Validate([]Report{report}); (err == nil) != test.valid {
				t.Fatalf("Validate() = %v, valid = %v", err, test.valid)
			}
		})
	}
}

func TestReportBilling(t *testing.T) {
	t.Parallel()
	for _, billing := range []string{"", "unknown", "subscription", "api_key"} {
		t.Run(billing, func(t *testing.T) {
			report := testReport()
			report.Billing = billing
			if err := Validate([]Report{report}); err != nil {
				t.Fatal(err)
			}
			want := billing
			if want == "" {
				want = "unknown"
			}
			if got := report.BillingBasis(); got != want {
				t.Fatalf("billing = %q, want %q", got, want)
			}
		})
	}
}

func TestAccountIdentityValidationAndSanitization(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		raw       string
		valid     bool
		sanitized string
	}{
		{"empty", "", true, ""},
		{"email", "operator@example.com", true, "operator@example.com"},
		{"handle", "example-org", true, "example-org"},
		{"short handle with dt_ prefix", "dt_ops", true, "dt_ops"},
		{"org label", "Example Consulting", true, "Example Consulting"},
		{"org label starting with basic", "Basic Fit", true, "Basic Fit"},
		{"email starting with ant-", "ant-farm@example.com", true, "ant-farm@example.com"},
		{"email with sk- domain", "operator@sk-consulting.example.com", true, "operator@sk-consulting.example.com"},
		{"handle with leading @", "@octocat", true, "@octocat"},
		{"unauthenticated", AccountIdentityUnauthenticated, true, AccountIdentityUnauthenticated},
		{"trimmed whitespace", "  operator@example.com  ", false, "operator@example.com"},
		{"control char", "operator@example.com\nsecret", false, ""},
		{"too long", strings.Repeat("a", MaxAccountIdentityLength+1), false, ""},
		{"openai api key", "sk-proj-1234567890abcdef", false, ""},
		{"secret after space", "org sk-proj-1234567890abcdef", false, ""},
		{"anthropic api key", "sk-ant-api03-1234567890", false, ""},
		{"secret with @ suffix", "sk-ant-api03-1234567890@x", false, ""},
		{"secret email local part", "sk-ant-api03-1234567890@example.com", false, ""},
		{"secret with leading @", "@sk-proj-1234567890abcdef", false, ""},
		{"url with embedded credentials", "https://user:password@host.example.com", false, ""},
		{"userinfo credentials", "user:password@host", false, ""},
		{"jwt before @", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig@example.com", false, ""},
		{"opaque token before @", strings.Repeat("Ab12", 12) + "@example.com", false, ""},
		{"google oauth token", "ya29.a0AfH6SMBx1234567890", false, ""},
		{"jwt token", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig", false, ""},
		{"bearer header", "Bearer secret-value", false, ""},
		{"basic auth header", "Basic dXNlcjpwYXNzd29yZA==", false, ""},
		{"cookie assignment", "cookie=session123", false, ""},
		{"cookie header with session", "Cookie: session=example-value", false, ""},
		{"cookie header", "Cookie: theme=dark", false, ""},
		{"set-cookie header", "Set-Cookie: sid=example-value", false, ""},
		{"session assignment", "session=example-value", false, ""},
		{"session id assignment", "session_id=example-value", false, ""},
		{"opaque high entropy token", strings.Repeat("Ab12", 12), false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := testReport()
			report.AccountIdentity = test.raw
			if err := Validate([]Report{report}); (err == nil) != test.valid {
				t.Fatalf("Validate(%q) = %v, want valid=%v", test.raw, err, test.valid)
			}
			if got := SanitizeAccountIdentity(test.raw); got != test.sanitized {
				t.Fatalf("SanitizeAccountIdentity(%q) = %q, want %q", test.raw, got, test.sanitized)
			}
		})
	}
}
