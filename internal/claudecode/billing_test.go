package claudecode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

func TestInitBillingObservation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ source, auth, want string }{
		{"oauth", "", "subscription"}, {"", "claude.ai", "subscription"},
		{"ANTHROPIC_API_KEY", "", "api_key"}, {"apiKeyHelper", "", "api_key"},
		{"/login managed key", "", "api_key"}, {"user", "", "api_key"},
		{"project", "", "api_key"}, {"org", "", "api_key"}, {"temporary", "", "api_key"},
		{"none", "bedrock", "api_key"}, {"none", "", "unknown"},
		{"", "", "unknown"}, {"unrecognized", "", "unknown"},
	} {
		t.Run(test.source+"/"+test.auth, func(t *testing.T) {
			state := &turnState{}
			var got string
			err := state.apply(claudeEvent{Type: "system", Subtype: "init", SessionID: "session", APIKeySource: test.source, AuthSource: test.auth}, false, func(update runner.AgentUpdate) error { got = update.Billing; return nil })
			if err != nil || got != test.want {
				t.Fatalf("billing = %q, err = %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestNativeClaudeBilling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, raw, want, wantIdentity string
		fails                         bool
	}{
		{"subscription", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"none","email":"private@example.com"}`, "subscription", "private@example.com", false},
		{"org fallback", `{"loggedIn":true,"authMethod":"claude.ai","orgName":"Example Org"}`, "subscription", "Example Org", false},
		{"secret redacted", `{"loggedIn":true,"authMethod":"claude.ai","email":"sk-ant-api03-secret"}`, "subscription", "", false},
		{"oauth token", `{"loggedIn":true,"authMethod":"oauth_token"}`, "subscription", "", false},
		{"key overrides login", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"ANTHROPIC_API_KEY"}`, "api_key", "", false},
		{"third party", `{"loggedIn":true,"authMethod":"third_party"}`, "api_key", "", false},
		{"not signed in", `{"loggedIn":false,"authMethod":"none"}`, "unknown", providercapacity.AccountIdentityUnauthenticated, false},
		{"old client", `{}`, "unknown", "", false},
		{"invalid", `private@example.com`, "unknown", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			backend, err := NewAgentBackend(Options{CommandFactory: catCommand(path, "", 0)})
			if err != nil {
				t.Fatal(err)
			}
			status, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{
				Environment: procgroup.Environment{Variables: map[string]string{"HOME": t.TempDir()}},
			})
			if status.Billing != test.want || status.AccountIdentity != test.wantIdentity || (err != nil) != test.fails {
				t.Fatalf("status = %+v, err = %v, want billing=%q identity=%q", status, err, test.want, test.wantIdentity)
			}
			if err != nil && strings.Contains(err.Error(), "private@example.com") {
				t.Fatal("native content leaked into error")
			}
		})
	}
}

func TestClaudeProviderStatusOAuthUsage(t *testing.T) {
	t.Parallel()
	const wantReset = "2026-12-09T00:00:00Z"
	wantResetTime, err := time.Parse(time.RFC3339, wantReset)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name              string
		authStatus        map[string]any
		envToken          string
		writeCredsFile    bool
		omitStatusConfig  bool
		commandTemplate   string
		httpStatus        int
		httpBody          string
		wantCalls         int32
		wantBilling       string
		wantIdentity      string
		wantPrimaryKind   string
		wantPrimaryPct    float64
		wantSecondaryKind string
		wantSecondaryPct  float64
		wantSecondaryRst  bool
	}{
		{
			name:              "five hour and seven day from credentials file",
			authStatus:        map[string]any{"loggedIn": true, "authMethod": "claude.ai", "apiKeySource": "none", "email": "claude@example.com"},
			writeCredsFile:    true,
			httpStatus:        http.StatusOK,
			httpBody:          `{"five_hour":{"utilization":22.5,"resets_at":"2026-12-05T12:00:00Z"},"seven_day":{"utilization":49.0,"resets_at":"2026-12-09T00:00:00Z"}}`,
			wantCalls:         1,
			wantBilling:       "subscription",
			wantIdentity:      "claude@example.com",
			wantPrimaryKind:   "five_hour",
			wantPrimaryPct:    22.5,
			wantSecondaryKind: "seven_day",
			wantSecondaryPct:  49.0,
			wantSecondaryRst:  true,
		},
		{
			name:              "second backend derives config dir from command CLAUDE_CONFIG_DIR without status configDirectory",
			authStatus:        map[string]any{"loggedIn": true, "authMethod": "claude.ai", "apiKeySource": "none", "email": "design@example.com"},
			writeCredsFile:    true,
			omitStatusConfig:  true,
			commandTemplate:   `env CLAUDE_CONFIG_DIR='{{CONFIG_DIR}}' claude`,
			httpStatus:        http.StatusOK,
			httpBody:          `{"five_hour":{"utilization":12.0},"seven_day":{"utilization":35.0,"resets_at":"2026-12-09T00:00:00Z"}}`,
			wantCalls:         1,
			wantBilling:       "subscription",
			wantIdentity:      "design@example.com",
			wantPrimaryKind:   "five_hour",
			wantPrimaryPct:    12.0,
			wantSecondaryKind: "seven_day",
			wantSecondaryPct:  35.0,
			wantSecondaryRst:  true,
		},
		{
			name:              "second backend derives config dir from command HOME without status configDirectory",
			authStatus:        map[string]any{"loggedIn": true, "authMethod": "claude.ai", "apiKeySource": "none", "email": "design-home@example.com"},
			writeCredsFile:    true,
			omitStatusConfig:  true,
			commandTemplate:   `HOME="{{ALT_HOME}}" claude`,
			httpStatus:        http.StatusOK,
			httpBody:          `{"five_hour":null,"seven_day":{"utilization":41.0,"resets_at":"2026-12-09T00:00:00Z"}}`,
			wantCalls:         1,
			wantBilling:       "subscription",
			wantIdentity:      "design-home@example.com",
			wantSecondaryKind: "seven_day",
			wantSecondaryPct:  41.0,
			wantSecondaryRst:  true,
		},
		{
			name:              "seven day only when five hour is null",
			authStatus:        map[string]any{"loggedIn": true, "authMethod": "claude.ai", "email": "design@example.com"},
			envToken:          "sk-ant-oat01-env-secret-token",
			httpStatus:        http.StatusOK,
			httpBody:          `{"five_hour":null,"seven_day":{"utilization":48.2,"resets_at":"2026-12-09T00:00:00Z"}}`,
			wantCalls:         1,
			wantBilling:       "subscription",
			wantIdentity:      "design@example.com",
			wantSecondaryKind: "seven_day",
			wantSecondaryPct:  48.2,
			wantSecondaryRst:  true,
		},
		{
			name:           "rate limited usage endpoint degrades cleanly",
			authStatus:     map[string]any{"loggedIn": true, "authMethod": "claude.ai", "email": "claude@example.com"},
			writeCredsFile: true,
			httpStatus:     http.StatusTooManyRequests,
			httpBody:       `{"error":"rate_limited"}`,
			wantCalls:      1,
			wantBilling:    "subscription",
			wantIdentity:   "claude@example.com",
		},
		{
			name:           "api key billing skips oauth usage probe",
			authStatus:     map[string]any{"loggedIn": true, "authMethod": "claude.ai", "apiKeySource": "ANTHROPIC_API_KEY", "email": "claude@example.com"},
			writeCredsFile: true,
			httpStatus:     http.StatusOK,
			httpBody:       `{"seven_day":{"utilization":50.0}}`,
			wantCalls:      0,
			wantBilling:    "api_key",
			wantIdentity:   "claude@example.com",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			defaultHome := t.TempDir()
			defaultClaudeDir := filepath.Join(defaultHome, ".claude")
			if err := os.MkdirAll(defaultClaudeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(defaultClaudeDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-wrong-default-account"}}`), 0o600); err != nil {
				t.Fatal(err)
			}

			altHome := t.TempDir()
			configDir := t.TempDir()
			if strings.Contains(test.commandTemplate, "{{ALT_HOME}}") {
				configDir = filepath.Join(altHome, ".claude")
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			wantToken := test.envToken
			if test.writeCredsFile {
				if wantToken == "" {
					wantToken = "sk-ant-oat01-file-secret-token"
				}
				credsPath := filepath.Join(configDir, ".credentials.json")
				if err := os.WriteFile(credsPath, []byte(`{"claudeAiOauth":{"accessToken":"`+wantToken+`"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+wantToken {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("anthropic-beta") != claudeOAuthBetaHeader {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.httpStatus)
				_, _ = w.Write([]byte(test.httpBody))
			}))
			t.Cleanup(server.Close)

			payload := make(map[string]any, len(test.authStatus)+1)
			for k, v := range test.authStatus {
				payload[k] = v
			}
			if !test.omitStatusConfig {
				payload["configDirectory"] = configDir
			}
			rawAuth, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			statusPath := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(statusPath, rawAuth, 0o600); err != nil {
				t.Fatal(err)
			}
			optionConfigDir := ""
			if test.commandTemplate != "" {
				cmd := strings.ReplaceAll(test.commandTemplate, "{{CONFIG_DIR}}", configDir)
				cmd = strings.ReplaceAll(cmd, "{{ALT_HOME}}", altHome)
				optionConfigDir = ConfigDirFromCommand(cmd)
			}
			backend, err := NewAgentBackend(Options{
				CommandFactory: catCommand(statusPath, "", 0),
				ConfigDir:      optionConfigDir,
				UsageEndpoint:  server.URL,
				HTTPClient:     server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"HOME": defaultHome}
			if test.envToken != "" {
				env["CLAUDE_CODE_OAUTH_TOKEN"] = test.envToken
			}
			got, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{
				Environment: procgroup.Environment{Variables: env},
			})
			if err != nil {
				t.Fatalf("ProviderStatus() err = %v", err)
			}
			if calls.Load() != test.wantCalls {
				t.Fatalf("usage endpoint calls = %d, want %d", calls.Load(), test.wantCalls)
			}
			if got.Billing != test.wantBilling || got.AccountIdentity != test.wantIdentity {
				t.Fatalf("status = %+v, want billing=%q identity=%q", got, test.wantBilling, test.wantIdentity)
			}
			if strings.Contains(got.AccountIdentity, wantToken) && wantToken != "" {
				t.Fatal("oauth token leaked into account identity")
			}
			if test.wantPrimaryKind == "" && test.wantSecondaryKind == "" {
				if got.RateLimits != nil {
					t.Fatalf("RateLimits = %+v, want nil", got.RateLimits)
				}
				return
			}
			if got.RateLimits == nil {
				t.Fatal("RateLimits = nil, want populated")
			}
			if test.wantPrimaryKind != "" {
				if got.RateLimits.Primary == nil || got.RateLimits.Primary.WindowKind != test.wantPrimaryKind || got.RateLimits.Primary.PercentUsed == nil || *got.RateLimits.Primary.PercentUsed != test.wantPrimaryPct {
					t.Fatalf("Primary = %+v, want kind=%q pct=%v", got.RateLimits.Primary, test.wantPrimaryKind, test.wantPrimaryPct)
				}
			} else if got.RateLimits.Primary != nil {
				t.Fatalf("Primary = %+v, want nil", got.RateLimits.Primary)
			}
			if test.wantSecondaryKind != "" {
				if got.RateLimits.Secondary == nil || got.RateLimits.Secondary.WindowKind != test.wantSecondaryKind || got.RateLimits.Secondary.PercentUsed == nil || *got.RateLimits.Secondary.PercentUsed != test.wantSecondaryPct {
					t.Fatalf("Secondary = %+v, want kind=%q pct=%v", got.RateLimits.Secondary, test.wantSecondaryKind, test.wantSecondaryPct)
				}
				if test.wantSecondaryRst && (got.RateLimits.Secondary.ResetAt == nil || !got.RateLimits.Secondary.ResetAt.Equal(wantResetTime)) {
					t.Fatalf("Secondary.ResetAt = %v, want %v", got.RateLimits.Secondary.ResetAt, wantResetTime)
				}
			}
		})
	}
}

func TestClaudeProviderStatusInheritedOAuthToken(t *testing.T) {
	const wantToken = "sk-ant-oat01-inherited-secret-token"
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", wantToken)

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("anthropic-beta") != claudeOAuthBetaHeader {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":19.0},"seven_day":{"utilization":54.0,"resets_at":"2026-12-09T00:00:00Z"}}`))
	}))
	t.Cleanup(server.Close)

	statusPath := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(statusPath, []byte(`{"loggedIn":true,"authMethod":"oauth_token","email":"inherited@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backend, err := NewAgentBackend(Options{
		CommandFactory: catCommand(statusPath, "", 0),
		UsageEndpoint:  server.URL,
		HTTPClient:     server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{})
	if err != nil {
		t.Fatalf("ProviderStatus() err = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage endpoint calls = %d, want 1", calls.Load())
	}
	if got.Billing != "subscription" || got.AccountIdentity != "inherited@example.com" {
		t.Fatalf("status = %+v, want subscription inherited@example.com", got)
	}
	if got.RateLimits == nil || got.RateLimits.Primary == nil || got.RateLimits.Primary.WindowKind != "five_hour" || got.RateLimits.Primary.PercentUsed == nil || *got.RateLimits.Primary.PercentUsed != 19.0 {
		t.Fatalf("Primary = %+v, want five_hour 19%%", got.RateLimits)
	}
	if got.RateLimits.Secondary == nil || got.RateLimits.Secondary.WindowKind != "seven_day" || got.RateLimits.Secondary.PercentUsed == nil || *got.RateLimits.Secondary.PercentUsed != 54.0 {
		t.Fatalf("Secondary = %+v, want seven_day 54%%", got.RateLimits)
	}
}

func TestProviderStatusBindsAuthAndUsageToEffectiveProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires POSIX sh")
	}
	tokenA := "oauth-token-account-a"
	tokenB := "oauth-token-account-b"
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tokenA)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer " + tokenA:
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":12.0},"seven_day":{"utilization":22.0,"resets_at":"2026-12-09T00:00:00Z"}}`))
		case "Bearer " + tokenB:
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":44.0},"seven_day":{"utilization":68.0,"resets_at":"2026-12-10T00:00:00Z"}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)

	designDir := filepath.Join(t.TempDir(), "claude-design")
	if err := os.MkdirAll(designDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"`+tokenB+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	scriptPath := filepath.Join(t.TempDir(), "fake-claude.sh")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"status\" ]; then\n  if [ -n \"$CLAUDE_CODE_OAUTH_TOKEN\" ]; then\n    printf '{\"loggedIn\":true,\"authMethod\":\"oauth_token\",\"email\":\"account-a@example.com\"}'\n  elif [ \"$CLAUDE_CONFIG_DIR\" = \"" + designDir + "\" ]; then\n    printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"design-b@example.com\",\"configDirectory\":\"%s\"}' \"$CLAUDE_CONFIG_DIR\"\n  else\n    printf '{\"loggedIn\":false}'\n  fi\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		command   string
		wantEmail string
		wantFive  float64
		wantSeven float64
	}{
		{
			name:      "inherited token profile",
			command:   scriptPath,
			wantEmail: "account-a@example.com",
			wantFive:  12.0,
			wantSeven: 22.0,
		},
		{
			name:      "unset inherited token and select design config dir",
			command:   "unset CLAUDE_CODE_OAUTH_TOKEN; CLAUDE_CONFIG_DIR=" + designDir + " " + scriptPath,
			wantEmail: "design-b@example.com",
			wantFive:  44.0,
			wantSeven: 68.0,
		},
		{
			name:      "env -u inherited token and select design config dir",
			command:   "env -u CLAUDE_CODE_OAUTH_TOKEN CLAUDE_CONFIG_DIR=" + designDir + " " + scriptPath,
			wantEmail: "design-b@example.com",
			wantFive:  44.0,
			wantSeven: 68.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, err := NewAgentBackend(Options{
				Command: tc.command,
				CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
					return commandshell.CommandWithArgs(ctx, tc.command, "", args)
				},
				ConfigDir:      ConfigDirFromCommand(tc.command),
				UsageEndpoint:  server.URL,
				HTTPClient:     server.Client(),
				KeychainLookup: func(context.Context, string) string { return "" },
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{})
			if err != nil {
				t.Fatalf("ProviderStatus() err = %v", err)
			}
			if got.Billing != "subscription" || got.AccountIdentity != tc.wantEmail {
				t.Fatalf("status = %+v, want subscription %s", got, tc.wantEmail)
			}
			if got.RateLimits == nil || got.RateLimits.Primary == nil || got.RateLimits.Primary.PercentUsed == nil || *got.RateLimits.Primary.PercentUsed != tc.wantFive {
				t.Fatalf("Primary = %+v, want five_hour %.0f%%", got.RateLimits, tc.wantFive)
			}
			if got.RateLimits.Secondary == nil || got.RateLimits.Secondary.PercentUsed == nil || *got.RateLimits.Secondary.PercentUsed != tc.wantSeven {
				t.Fatalf("Secondary = %+v, want seven_day %.0f%%", got.RateLimits, tc.wantSeven)
			}
		})
	}
}
