package antigravity

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
)

func TestAntigravityProviderStatus(t *testing.T) {
	t.Parallel()
	resetWeekly := "2026-12-08T23:51:08Z"
	resetFiveHour := "2026-12-05T02:51:08Z"
	validUsage := `{
		"status": "SUCCESS",
		"command": {
			"name": "usage",
			"data": {
				"groups": [
					{
						"name": "Gemini Models",
						"buckets": [
							{"id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.16, "reset_time": "` + resetWeekly + `"},
							{"id": "gemini-5h", "window": "5h", "remaining_fraction": 0.72, "reset_time": "` + resetFiveHour + `"}
						]
					},
					{
						"name": "Claude and GPT models",
						"buckets": [
							{"id": "3p-weekly", "window": "weekly", "remaining_fraction": 0.29, "reset_time": "2026-12-08T16:58:21Z"},
							{"id": "3p-5h", "window": "5h", "remaining_fraction": 0.58, "reset_time": "2026-12-05T03:27:49Z"}
						]
					}
				]
			}
		}
	}`

	for _, test := range []struct {
		name         string
		provider     string
		stdout       string
		stderr       string
		exitCode     int
		googleAcct   string
		wantBilling  string
		wantIdentity string
		wantFiveHour *float64
		wantWeekly   *float64
		wantErr      bool
	}{
		{
			name:         "gemini provider selects gemini buckets and google account file",
			provider:     "google",
			stdout:       validUsage,
			googleAcct:   `{"active":"operator@example.com","old":[]}`,
			wantBilling:  "subscription",
			wantIdentity: "operator@example.com",
			wantFiveHour: new(28.0),
			wantWeekly:   new(84.0),
		},
		{
			name:         "no provider selects highest utilization per window",
			stdout:       validUsage,
			wantBilling:  "subscription",
			wantIdentity: "",
			wantFiveHour: new(42.0),
			wantWeekly:   new(84.0),
		},
		{
			name:         "redacts secret-like account identity",
			stdout:       `{"email":"ya29.a0AfH6SMBxSecretToken","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.5}]}]}}}`,
			googleAcct:   `{"active":"sk-proj-secret-key"}`,
			wantBilling:  "subscription",
			wantIdentity: "",
			wantFiveHour: new(50.0),
		},
		{
			name:         "unauthenticated stderr degrades cleanly",
			stderr:       "error: not logged in; please sign in",
			exitCode:     1,
			wantBilling:  "unknown",
			wantIdentity: providercapacity.AccountIdentityUnauthenticated,
		},
		{
			name:        "command failure returns error",
			stderr:      "connection reset",
			exitCode:    1,
			wantBilling: "unknown",
			wantErr:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			if test.googleAcct != "" {
				geminiDir := filepath.Join(home, ".gemini")
				if err := os.MkdirAll(geminiDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(geminiDir, "google_accounts.json"), []byte(test.googleAcct), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stdoutFile := filepath.Join(t.TempDir(), "stdout.json")
			stderrFile := filepath.Join(t.TempDir(), "stderr.txt")
			if err := os.WriteFile(stdoutFile, []byte(test.stdout), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stderrFile, []byte(test.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			backend, err := NewAgentBackend(Options{
				Home:     home,
				Provider: test.provider,
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					if len(args) != 2 || args[0] != "usage" || args[1] != "--json" {
						t.Errorf("unexpected args: %v", args)
					}
					script := "cat " + stdoutFile + "; cat " + stderrFile + " >&2; exit "
					if test.exitCode == 0 {
						script += "0"
					} else {
						script += "1"
					}
					return exec.CommandContext(ctx, "/bin/sh", "-c", script)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			status, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{})
			if (err != nil) != test.wantErr {
				t.Fatalf("ProviderStatus() err = %v, wantErr = %v", err, test.wantErr)
			}
			if status.Billing != test.wantBilling || status.AccountIdentity != test.wantIdentity {
				t.Fatalf("status = %+v, want billing=%q identity=%q", status, test.wantBilling, test.wantIdentity)
			}
			if test.wantFiveHour != nil {
				if status.RateLimits == nil || status.RateLimits.Primary == nil || status.RateLimits.Primary.PercentUsed == nil || math.Abs(*status.RateLimits.Primary.PercentUsed-*test.wantFiveHour) > 0.01 {
					t.Fatalf("primary = %+v, want %.2f", status.RateLimits, *test.wantFiveHour)
				}
			}
			if test.wantWeekly != nil {
				if status.RateLimits == nil || status.RateLimits.Secondary == nil || status.RateLimits.Secondary.PercentUsed == nil || math.Abs(*status.RateLimits.Secondary.PercentUsed-*test.wantWeekly) > 0.01 {
					t.Fatalf("secondary = %+v, want %.2f", status.RateLimits, *test.wantWeekly)
				}
				wantReset, _ := time.Parse(time.RFC3339, resetWeekly)
				if test.provider == "google" && (status.RateLimits.Secondary.ResetAt == nil || !status.RateLimits.Secondary.ResetAt.Equal(wantReset)) {
					t.Fatalf("weekly reset = %v, want %v", status.RateLimits.Secondary.ResetAt, wantReset)
				}
			}
		})
	}
}
