package antigravity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestReadCapacityAndBilling(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 17, 45, 0, 0, time.UTC)
	tests := []struct {
		name          string
		raw           string
		logText       string
		exitCode      int
		wantErr       bool
		wantBilling   string
		wantAccount   string
		want5h        *float64
		wantWeekly    *float64
		want5hReset   time.Time
		wantWeekReset time.Time
		wantExhausted bool
	}{
		{
			name:          "gemini 5h and weekly buckets",
			raw:           `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.832,"reset_time":"2026-12-12T21:51:29Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.7465,"reset_time":"2026-12-06T17:51:29Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`,
			logText:       "I1208 17:21:49.417054 1 server_oauth.go:221] applyAuthResult: email=operator@example.com, authMethod=consumer, quotaProject=\n",
			wantBilling:   "subscription",
			wantAccount:   "operator@example.com",
			want5h:        new(25.0),
			wantWeekly:    new(17.0),
			want5hReset:   time.Date(2026, 12, 6, 17, 51, 29, 0, time.UTC),
			wantWeekReset: time.Date(2026, 12, 12, 21, 51, 29, 0, time.UTC),
		},
		{
			name:          "exhausted 5h bucket and epoch-zero reset ignored",
			raw:           `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"1970-01-01T00:00:00Z"},{"id":"gemini-weekly","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`,
			wantBilling:   "subscription",
			want5h:        new(100.0),
			wantWeekly:    new(0.0),
			wantExhausted: true,
		},
		{
			name:          "tiny remaining fraction rounds to 100 but is not exhausted",
			raw:           `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.004,"reset_time":"2026-12-06T17:51:29Z"},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.5,"reset_time":"2026-12-12T21:51:29Z"}]}]}}}`,
			wantBilling:   "subscription",
			want5h:        new(100.0),
			wantWeekly:    new(50.0),
			want5hReset:   time.Date(2026, 12, 6, 17, 51, 29, 0, time.UTC),
			wantWeekReset: time.Date(2026, 12, 12, 21, 51, 29, 0, time.UTC),
			wantExhausted: false,
		},
		{
			name:        "null remaining_fraction and disabled buckets skipped",
			raw:         `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":null,"reset_time":"2026-12-06T17:51:29Z"},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"disabled":true,"reset_time":"2026-12-12T21:51:29Z"}]}]}}}`,
			wantBilling: "subscription",
		},
		{
			name:        "command fails",
			raw:         `{}`,
			exitCode:    1,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "invalid json",
			raw:         `not-json`,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "unsuccessful status",
			raw:         `{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`,
			wantErr:     true,
			wantBilling: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.json")
			if err := os.WriteFile(path, []byte(tt.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			var gotArgs []string
			backend, err := NewAgentBackend(Options{
				BackendID: "antigravity",
				Now:       func() time.Time { return now },
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					gotArgs = slices.Clone(args)
					if tt.logText != "" && len(args) >= 2 && args[0] == "--log-file" {
						_ = os.WriteFile(args[1], []byte(tt.logText), 0o600)
					}
					if tt.exitCode != 0 {
						return exec.CommandContext(ctx, "sh", "-c", "exit 1")
					}
					return exec.CommandContext(ctx, "cat", path)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			billing, err := backend.BillingBasis(t.Context(), runner.AgentProcessRequest{})
			if billing != tt.wantBilling || (err != nil) != tt.wantErr {
				t.Fatalf("BillingBasis() = (%q, %v), want (%q, err=%v)", billing, err, tt.wantBilling, tt.wantErr)
			}
			if len(gotArgs) != 4 || gotArgs[0] != "--log-file" || gotArgs[1] == "" || !slices.Equal(gotArgs[2:], []string{"usage", "--json"}) {
				t.Fatalf("args = %v, want [--log-file <path> usage --json]", gotArgs)
			}
			obs, err := backend.ReadCapacity(t.Context())
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadCapacity() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if obs.Billing != "subscription" || obs.AccountLabel != tt.wantAccount || obs.AccountKnown != (tt.wantAccount != "") {
				t.Fatalf("observation billing/label/known = (%q, %q, %v), want (subscription, %q, %v)", obs.Billing, obs.AccountLabel, obs.AccountKnown, tt.wantAccount, tt.wantAccount != "")
			}
			if obs.Status.Exhausted != tt.wantExhausted || obs.Status.Available == tt.wantExhausted {
				t.Fatalf("status = %+v, want exhausted=%v", obs.Status, tt.wantExhausted)
			}
			if tt.want5h == nil && tt.wantWeekly == nil {
				if obs.RateLimits != nil {
					t.Fatalf("rate limits = %#v, want nil when all buckets skipped", obs.RateLimits)
				}
				return
			}
			if obs.RateLimits == nil || obs.RateLimits.Primary == nil || obs.RateLimits.Secondary == nil {
				t.Fatalf("rate limits = %#v, want both Primary and Secondary", obs.RateLimits)
			}
			if got := obs.RateLimits.Primary; got.WindowKind != "five_hour" || got.PercentUsed == nil || *got.PercentUsed != *tt.want5h {
				t.Fatalf("Primary = %#v, want five_hour %.0f%%", got, *tt.want5h)
			}
			wantPrimaryStatus := telemetry.RateLimitStatusAvailable
			if tt.wantExhausted {
				wantPrimaryStatus = telemetry.RateLimitStatusExhausted
			}
			if obs.RateLimits.Primary.Status != wantPrimaryStatus {
				t.Fatalf("Primary.Status = %q, want %q", obs.RateLimits.Primary.Status, wantPrimaryStatus)
			}
			if obs.RateLimits.Secondary.Status != telemetry.RateLimitStatusAvailable {
				t.Fatalf("Secondary.Status = %q, want %q", obs.RateLimits.Secondary.Status, telemetry.RateLimitStatusAvailable)
			}
			if tt.want5hReset.IsZero() {
				if obs.RateLimits.Primary.ResetAt != nil {
					t.Fatalf("Primary.ResetAt = %v, want nil", obs.RateLimits.Primary.ResetAt)
				}
			} else if obs.RateLimits.Primary.ResetAt == nil || !obs.RateLimits.Primary.ResetAt.Equal(tt.want5hReset) {
				t.Fatalf("Primary.ResetAt = %v, want %v", obs.RateLimits.Primary.ResetAt, tt.want5hReset)
			}
			if got := obs.RateLimits.Secondary; got.WindowKind != "weekly" || got.PercentUsed == nil || *got.PercentUsed != *tt.wantWeekly {
				t.Fatalf("Secondary = %#v, want weekly %.0f%%", got, *tt.wantWeekly)
			}
			if tt.wantWeekReset.IsZero() {
				if obs.RateLimits.Secondary.ResetAt != nil {
					t.Fatalf("Secondary.ResetAt = %v, want nil", obs.RateLimits.Secondary.ResetAt)
				}
			} else if obs.RateLimits.Secondary.ResetAt == nil || !obs.RateLimits.Secondary.ResetAt.Equal(tt.wantWeekReset) {
				t.Fatalf("Secondary.ResetAt = %v, want %v", obs.RateLimits.Secondary.ResetAt, tt.wantWeekReset)
			}
		})
	}
}

func TestCapacityAccount(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for _, tt := range []struct {
		name string
		opts Options
		want string
	}{
		{"home takes precedence", Options{BackendID: "agy", Home: home}, home},
		{"backend id fallback", Options{BackendID: "agy-primary"}, "agy-primary"},
		{"kind fallback", Options{}, BackendKind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.CommandFactory = func(ctx context.Context, _ []string) *exec.Cmd { return exec.CommandContext(ctx, "true") }
			backend, err := NewAgentBackend(tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := backend.CapacityAccount(); got != tt.want {
				t.Fatalf("CapacityAccount() = %q, want %q", got, tt.want)
			}
		})
	}
}
