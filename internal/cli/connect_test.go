package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestParseGitHubRepositoryURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "https with git suffix", input: "https://github.com/example-org/example-repo.git", want: "example-org/example-repo"},
		{name: "https without suffix", input: "https://github.com/example-org/example-repo", want: "example-org/example-repo"},
		{name: "ssh scp syntax", input: "git@github.com:example-org/example-repo.git", want: "example-org/example-repo"},
		{name: "ssh url syntax", input: "ssh://git@github.com/example-org/example-repo.git", want: "example-org/example-repo"},
		{name: "empty", input: "", wantErr: true},
		{name: "missing repo", input: "https://github.com/example-org", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseGitHubRepositoryURL(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseGitHubRepositoryURL(%q) = %q, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGitHubRepositoryURL(%q) error = %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("parseGitHubRepositoryURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestNormalizeCloudBaseURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "plain base", input: "https://cloud.detent.build/", want: "https://cloud.detent.build"},
		{name: "strips organization suffix", input: "https://cloud.detent.build/organizations/org_example", want: "https://cloud.detent.build"},
		{name: "invalid query", input: "https://cloud.detent.build?foo=bar", wantErr: true},
		{name: "empty", input: "  ", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := normalizeCloudBaseURL(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizeCloudBaseURL(%q) = %q, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeCloudBaseURL(%q) error = %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("normalizeCloudBaseURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}

	t.Run("openSystemBrowser_rejects_non_http_schemes", func(t *testing.T) {
		t.Parallel()
		for _, badURL := range []string{
			"",
			"   ",
			"file:///etc/passwd",
			"javascript:alert(1)",
			"ftp://example.com/resource",
			"https:///missing-host",
			"https://:443/path",
			"https://example.org:65536/path",
			"://bad-url",
		} {
			if err := openSystemBrowser(t.Context(), badURL); err == nil {
				t.Fatalf("openSystemBrowser(%q) = nil, want error", badURL)
			}
		}
	})
}

func TestDefaultConnectIsolationTier(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		goos   string
		report isolation.Report
		want   string
	}{
		{name: "windows falls back to native-trusted", goos: "windows", want: isolation.NativeTrusted},
		{name: "darwin with sandbox support", goos: "darwin", report: isolation.Report{"claude": {"sandbox", "native-trusted"}}, want: isolation.Sandbox},
		{name: "linux without sandbox support", goos: "linux", report: isolation.Report{"claude": {"native-trusted"}}, want: isolation.NativeTrusted},
		{name: "empty probe defaults to sandbox", goos: "darwin", report: isolation.Report{}, want: isolation.Sandbox},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := defaultConnectIsolationTier(t.Context(), connectDeps{
				goos: tc.goos,
				probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
					return tc.report, nil
				},
			})
			if got != tc.want {
				t.Fatalf("defaultConnectIsolationTier() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDetectConnectIsolationNote(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		goos             string
		detectedTier     string
		selectedProvider string
		providers        []string
		want             string
	}{
		{name: "windows reports platform", goos: "windows", detectedTier: isolation.NativeTrusted, want: oauth.RunnerIsolationNotePlatform},
		{name: "antigravity detected reports antigravity", goos: "darwin", detectedTier: isolation.Sandbox, selectedProvider: "claude", providers: []string{"claude", "agy"}, want: oauth.RunnerIsolationNoteAntigravity},
		{name: "opencode selected reports opencode", goos: "linux", detectedTier: isolation.Sandbox, selectedProvider: "opencode", providers: []string{"opencode"}, want: oauth.RunnerIsolationNoteOpenCode},
		{name: "native-trusted probe reports backend", goos: "linux", detectedTier: isolation.NativeTrusted, selectedProvider: "claude", providers: []string{"claude"}, want: oauth.RunnerIsolationNoteBackend},
		{name: "sandbox with claude has no note", goos: "darwin", detectedTier: isolation.Sandbox, selectedProvider: "claude", providers: []string{"claude"}, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := detectConnectIsolationNote(tc.goos, tc.detectedTier, tc.selectedProvider, tc.providers); got != tc.want {
				t.Fatalf("detectConnectIsolationNote() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConnectIsolationTierBrowserChoice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		explicitTier string
		providers    []string
		callbackTier string
		tokenTier    string
		wantQuery    string
		wantNote     string
		wantTier     string
		wantErr      string
	}{
		{
			name:      "browser chooses native-trusted with antigravity note",
			providers: []string{"claude", "agy"}, callbackTier: isolation.NativeTrusted, tokenTier: isolation.NativeTrusted,
			wantQuery: isolation.Sandbox, wantNote: oauth.RunnerIsolationNoteAntigravity, wantTier: isolation.NativeTrusted,
		},
		{
			name:         "explicit CLI isolation-tier overrides browser choice",
			explicitTier: isolation.Sandbox, providers: []string{"claude"}, callbackTier: isolation.NativeTrusted, tokenTier: isolation.NativeTrusted,
			wantQuery: isolation.Sandbox, wantTier: isolation.Sandbox,
		},
		{
			name:         "explicit native-trusted does not fabricate backend requirement note",
			explicitTier: isolation.NativeTrusted, providers: []string{"claude"}, callbackTier: isolation.NativeTrusted, tokenTier: isolation.NativeTrusted,
			wantQuery: isolation.NativeTrusted, wantNote: "", wantTier: isolation.NativeTrusted,
		},
		{
			name:      "callback and token mismatch fails",
			providers: []string{"claude"}, callbackTier: isolation.Sandbox, tokenTier: isolation.NativeTrusted,
			wantQuery: isolation.Sandbox, wantErr: "agent access choice",
		},
		{
			name:      "invalid token tier fails",
			providers: []string{"claude"}, callbackTier: "root", tokenTier: "root",
			wantQuery: isolation.Sandbox, wantErr: "invalid agent access tier",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/oauth/register":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(oauth.Client{ID: "oauth_client_123"})
				case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
					_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
						AccessToken:         "oauth_access_123",
						TokenType:           "Bearer",
						ExpiresIn:           3600,
						Scope:               oauth.ScopeCLI,
						OrganizationID:      "org_example",
						OrganizationName:    "Example Org",
						OrganizationURL:     "http://" + r.Host + "/organizations/org_example",
						RunnerScope:         "organization",
						RunnerIsolationTier: tc.tokenTier,
					})
				case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runner-enrollments":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{"token": "enr_secret"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			var gotInput connectRegisterInput
			var stdout, stderr bytes.Buffer
			var format string
			httpClient := server.Client()
			cmd := newConnectCommandWithDeps(connectDeps{
				version:    "v1.0.0",
				goos:       "darwin",
				lookupEnv:  func(string) string { return "" },
				httpClient: httpClient,
				openBrowser: func(ctx context.Context, rawURL string) error {
					parsed, err := url.Parse(rawURL)
					if err != nil {
						return err
					}
					if got := parsed.Query().Get(oauth.RunnerIsolationTierParameter); got != tc.wantQuery {
						t.Errorf("authorize runner_isolation_tier = %q, want %q", got, tc.wantQuery)
					}
					if got := parsed.Query().Get(oauth.RunnerIsolationNoteParameter); got != tc.wantNote {
						t.Errorf("authorize runner_isolation_note = %q, want %q", got, tc.wantNote)
					}
					cbURL, err := url.Parse(parsed.Query().Get("redirect_uri"))
					if err != nil {
						return err
					}
					q := cbURL.Query()
					q.Set("code", "auth_code_123")
					q.Set("state", parsed.Query().Get("state"))
					q.Set("runner_scope", "organization")
					if tc.callbackTier != "" {
						q.Set(oauth.RunnerIsolationTierParameter, tc.callbackTier)
					}
					cbURL.RawQuery = q.Encode()
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, cbURL.String(), nil)
					if err != nil {
						return err
					}
					go func() {
						resp, reqErr := httpClient.Do(req)
						if reqErr == nil {
							_ = resp.Body.Close()
						}
					}()
					return nil
				},
				hostname: func() (string, error) { return "build-box", nil },
				checkCommand: func(_ context.Context, name string, _ ...string) bool {
					return slices.Contains(tc.providers, name)
				},
				probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
					return isolation.Report{"claude": {"sandbox", "native-trusted"}}, nil
				},
				register: func(_ *cobra.Command, input connectRegisterInput) error {
					gotInput = input
					return nil
				},
			})
			AddFormatFlag(cmd, &format)
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetIn(strings.NewReader(""))
			args := []string{"--url", server.URL, "--yes", "--no-project", "--format", "json"}
			if tc.explicitTier != "" {
				args = append(args, "--isolation-tier", tc.explicitTier)
			}
			cmd.SetArgs(args)

			err := cmd.ExecuteContext(t.Context())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("connect error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("connect error = %v\nstderr: %s", err, stderr.String())
			}
			if gotInput.isolationTier != tc.wantTier {
				t.Fatalf("registered isolationTier = %q, want %q", gotInput.isolationTier, tc.wantTier)
			}
			var got connectResult
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if got.IsolationTier != tc.wantTier {
				t.Fatalf("result IsolationTier = %q, want %q", got.IsolationTier, tc.wantTier)
			}
		})
	}
}

func TestConnectKeepExistingRunnerUpdatesIsolationTier(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failGet  bool
		failPut  bool
		wantTier string
		wantWarn bool
	}{
		{name: "updates existing runner isolation tier", wantTier: isolation.NativeTrusted},
		{name: "reports saved tier when update fails", failPut: true, wantTier: isolation.Sandbox, wantWarn: true},
		{name: "reports unknown tier when routing read fails", failGet: true, wantTier: "", wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var updatedTier string
			var server *httptest.Server
			identity := runnerauth.Identity{
				Binding: runnerauth.Binding{
					RunnerID:  "rnr_existing",
					MachineID: "mach_existing",
				},
				OrganizationID: "org_example",
				Scope:          "organization",
			}
			routing := runnerauth.Routing{
				DisplayName:   "Build host",
				State:         "active",
				Scope:         "organization",
				CapacityLimit: 1,
				IsolationTier: isolation.Sandbox,
			}
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/oauth/register":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(oauth.Client{ID: "oauth_client_123"})
				case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
					_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
						AccessToken:         "oauth_access_123",
						TokenType:           "Bearer",
						ExpiresIn:           3600,
						Scope:               oauth.ScopeCLI,
						OrganizationID:      "org_example",
						OrganizationName:    "Example Org",
						OrganizationURL:     server.URL + "/organizations/org_example",
						RunnerScope:         "organization",
						RunnerIsolationTier: isolation.NativeTrusted,
					})
				case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+identity.RunnerID:
					_ = json.NewEncoder(w).Encode(identity)
				case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+identity.RunnerID+"/routing":
					if tc.failGet {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(runnerauth.Runner{Binding: identity.Binding, OrganizationID: identity.OrganizationID, Revision: 4, Routing: routing})
				case r.Method == http.MethodPut && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+identity.RunnerID+"/routing":
					if tc.failPut {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
					var change runnerauth.RoutingChange
					if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
						t.Errorf("decode routing change: %v", err)
						http.Error(w, "bad json", http.StatusBadRequest)
						return
					}
					updatedTier = change.IsolationTier
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			dir := filepath.Join(t.TempDir(), "runner")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			paths := runnerPaths{config: filepath.Join(dir, "global.yaml"), identity: filepath.Join(dir, "identity.json"), workspaces: dir}
			file, err := runnerauth.Initialize(paths.identity, server.URL+"/organizations/org_example")
			if err != nil {
				t.Fatal(err)
			}
			identity.Binding = file.Identity.Binding
			file.Identity = identity
			if err := runnerauth.Save(paths.identity, file); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.config, []byte(""), 0600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			var format string
			httpClient := server.Client()
			cmd := newConnectCommandWithDeps(connectDeps{
				version:      "v1.0.0",
				goos:         "darwin",
				lookupEnv:    func(string) string { return "" },
				httpClient:   httpClient,
				resolvePaths: func(string, string) (runnerPaths, error) { return paths, nil },
				openBrowser: func(ctx context.Context, rawURL string) error {
					parsed, err := url.Parse(rawURL)
					if err != nil {
						return err
					}
					cbURL, err := url.Parse(parsed.Query().Get("redirect_uri"))
					if err != nil {
						return err
					}
					q := cbURL.Query()
					q.Set("code", "auth_code_123")
					q.Set("state", parsed.Query().Get("state"))
					q.Set("runner_scope", "organization")
					q.Set(oauth.RunnerIsolationTierParameter, isolation.NativeTrusted)
					cbURL.RawQuery = q.Encode()
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, cbURL.String(), nil)
					if err != nil {
						return err
					}
					go func() {
						resp, reqErr := httpClient.Do(req)
						if reqErr == nil {
							_ = resp.Body.Close()
						}
					}()
					return nil
				},
				hostname: func() (string, error) { return "build-box", nil },
				probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
					return isolation.Report{"claude": {"sandbox", "native-trusted"}}, nil
				},
			})
			AddFormatFlag(cmd, &format)
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs([]string{"--url", server.URL, "--yes", "--no-project", "--format", "json"})

			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatalf("connect error = %v\nstderr: %s", err, stderr.String())
			}
			var got connectResult
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if got.IsolationTier != tc.wantTier {
				t.Fatalf("result IsolationTier = %q, want %q", got.IsolationTier, tc.wantTier)
			}
			if !tc.failGet && !tc.failPut && updatedTier != isolation.NativeTrusted {
				t.Fatalf("updated runner IsolationTier = %q, want %q", updatedTier, isolation.NativeTrusted)
			}
			hasWarn := slices.ContainsFunc(got.Warnings, func(w string) bool {
				return strings.Contains(w, "Could not apply or confirm the runner settings")
			})
			if hasWarn != tc.wantWarn {
				t.Fatalf("settings warning = %t, want %t (warnings=%v)", hasWarn, tc.wantWarn, got.Warnings)
			}
		})
	}
}

func TestConnectCommandEndToEnd(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, explicit, callback, token, existing, want, wantErr string
	}{
		{"hostname fallback", "", "", "", "", "build-box", ""},
		{"explicit fallback", "Build host", "", "", "", "Build host", ""},
		{"edited hostname", "", "Build host", "Build host", "", "Build host", ""},
		{"token only", "", "", "Build host", "", "Build host", ""},
		{"edited explicit name", "Build host", "Test host", "Test host", "", "Test host", ""},
		{"callback name is ignored with older Cloud", "Build host", "Other host", "", "", "Build host", ""},
		{"callback must agree with token", "", "Other host", "Build host", "", "", "did not match"},
		{"same hostname keeps the saved name", "", "build-box", "build-box", "Build host", "Build host", ""},
		{"older cloud keeps the saved name", "", "", "", "Build host", "Build host", ""},
		{"older cloud keeps the saved name with an explicit prefill", "Test host", "", "", "Build host", "Build host", ""},
		{"edited browser name updates a kept runner", "", "Test host", "Test host", "Build host", "Test host", ""},
		{"explicit name updates a kept runner", "Test host", "Test host", "Test host", "Build host", "Test host", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnectCommandEndToEnd(t, tt.explicit, tt.callback, tt.token, tt.existing, tt.want, tt.wantErr)
		})
	}
}

func testConnectCommandEndToEnd(t *testing.T, explicit, callback, token, existing, wantName, wantErr string) {
	t.Helper()
	var (
		mu              sync.Mutex
		registeredName  string
		registeredScope string
		boundRepository string
		registeredInput connectRegisterInput
		enrollment      runnerauth.EnrollmentRequest
		updated         map[string]any
	)
	dir := filepath.Join(t.TempDir(), "runner")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	paths := runnerPaths{identity: filepath.Join(dir, "identity"), config: filepath.Join(dir, "detent.yaml"), workspaces: filepath.Join(dir, "workspaces")}
	binding := runnerauth.NewBinding()
	identity := runnerauth.Identity{Binding: binding, Scope: "projects", OrganizationID: "org_example", ProjectIDs: []tracker.ProjectID{"prj_approved"}, Operations: []string{runnerauth.Read}, ExpiresAt: time.Now().Add(time.Hour)}
	routing := runnerauth.Routing{DisplayName: existing, State: "draining", Scope: identity.Scope, ProjectIDs: identity.ProjectIDs, CapacityLimit: 3, IsolationTier: "sandbox"}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+binding.RunnerID:
			_ = json.NewEncoder(w).Encode(identity)
		case r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+binding.RunnerID+"/routing":
			if r.Header.Get("Authorization") != "Bearer oauth_access_test" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(runnerauth.Runner{Binding: binding, OrganizationID: identity.OrganizationID, Revision: 7, Routing: routing})
			case http.MethodPut:
				mu.Lock()
				defer mu.Unlock()
				if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
					http.Error(w, "invalid routing", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(struct{}{})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/register":
			var req oauth.Client
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			registeredName = req.Name
			mu.Unlock()
			req.ID = "oauth_client_test"
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(req)
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Form.Get("resource") != server.URL+"/cli" || r.Form.Get("code") != "auth_code_123" {
				http.Error(w, "invalid grant", http.StatusBadRequest)
				return
			}
			mu.Lock()
			registeredScope = r.Form.Get("scope")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
				AccessToken:      "oauth_access_test",
				TokenType:        "Bearer",
				ExpiresIn:        3600,
				RefreshToken:     "oauth_refresh_test",
				Scope:            oauth.ScopeCLI,
				OrganizationID:   "org_example",
				OrganizationName: "Example Org",
				OrganizationURL:  server.URL + "/organizations/org_example",
				RunnerScope:      "projects",
				RunnerProjectIDs: []string{"prj_approved"},
				RunnerName:       token,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runner-enrollments":
			if r.Header.Get("Authorization") != "Bearer oauth_access_test" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var request runnerauth.EnrollmentRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			enrollment = request
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id":         "enr_123",
				"token":      "det_enroll_secret",
				"expires_at": "2026-12-02T16:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"project_id": "prj_example"})
		case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects/prj_example/integration":
			_ = json.NewEncoder(w).Encode(map[string]string{"revision": "1"})
		case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects/prj_example/onboarding/repository":
			var body struct {
				Repository string `json:"repository"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			boundRepository = body.Repository
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"checkout_repository": body.Repository})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var resolvePaths func(string, string) (runnerPaths, error)
	if existing != "" {
		hubURL := server.URL + "/organizations/org_example"
		file, err := runnerauth.Initialize(paths.identity, hubURL)
		if err != nil {
			t.Fatal(err)
		}
		binding = file.Identity.Binding
		identity.Binding = binding
		file.Identity = identity
		if err := runnerauth.Save(paths.identity, file); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.config, []byte(""), 0600); err != nil {
			t.Fatal(err)
		}
		resolvePaths = func(string, string) (runnerPaths, error) { return paths, nil }
	}
	httpClient := server.Client()
	var stdout, stderr bytes.Buffer
	var format string
	cmd := newConnectCommandWithDeps(connectDeps{
		version:      "v1.0.0",
		goos:         "darwin",
		lookupEnv:    func(string) string { return "" },
		httpClient:   httpClient,
		resolvePaths: resolvePaths,
		openBrowser: func(ctx context.Context, rawURL string) error {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				return err
			}
			if parsed.Query().Get("runner_scope") != "choose" {
				return errors.New("sign-in did not ask the browser for a project choice")
			}
			if parsed.Query().Get("runner_name_edit") != "true" {
				t.Error("loopback authorization did not advertise name editing")
			}
			redirect := parsed.Query().Get("redirect_uri")
			state := parsed.Query().Get("state")
			cbURL, err := url.Parse(redirect)
			if err != nil {
				return err
			}
			q := cbURL.Query()
			q.Set("code", "auth_code_123")
			q.Set("state", state)
			q.Set("runner_scope", "projects")
			if callback != "" {
				q.Set("runner_name", callback)
			}
			cbURL.RawQuery = q.Encode()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, cbURL.String(), nil)
			if err != nil {
				return err
			}
			go func() {
				resp, reqErr := httpClient.Do(req)
				if reqErr == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		hostname:  func() (string, error) { return "build-box", nil },
		getwd:     func() (string, error) { return "/tmp/example-repo", nil },
		gitOrigin: func(context.Context, string) (string, error) { return "example-org/example-repo", nil },
		checkCommand: func(_ context.Context, name string, _ ...string) bool {
			return name == "claude" || name == "gh"
		},
		probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
			return isolation.Report{"claude": {"sandbox", "native-trusted"}}, nil
		},
		register: func(_ *cobra.Command, input connectRegisterInput) error {
			mu.Lock()
			registeredInput = input
			mu.Unlock()
			return nil
		},
	})
	AddFormatFlag(cmd, &format)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	args := []string{"--url", server.URL, "--yes", "--format", "json"}
	if explicit != "" {
		args = append(args, "--name", explicit)
	}
	cmd.SetArgs(args)

	err := cmd.ExecuteContext(t.Context())
	if wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("connect error = %v, want %q", err, wantErr)
		}
		return
	}
	if err != nil {
		t.Fatalf("connect execute error = %v\nstderr: %s", err, stderr.String())
	}

	var got connectResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode connect output: %v\nraw: %s", err, stdout.String())
	}
	if got.OrganizationID != "org_example" || got.ProjectID != "prj_example" || got.Repository != "example-org/example-repo" {
		t.Fatalf("unexpected connect result: %+v", got)
	}
	if got.IsolationTier != isolation.Sandbox {
		t.Fatalf("isolation tier = %q, want %q", got.IsolationTier, isolation.Sandbox)
	}
	mu.Lock()
	defer mu.Unlock()
	if wantPrefill := "Detent CLI (" + firstNonBlankString(explicit, "build-box") + ")"; registeredName != wantPrefill {
		t.Fatalf("registered client name = %q, want %q", registeredName, wantPrefill)
	}
	if registeredScope != oauth.ScopeCLI {
		t.Fatalf("registered scope = %q, want %q", registeredScope, oauth.ScopeCLI)
	}
	if existing != "" {
		if got.Registration.RunnerID != binding.RunnerID || registeredInput.name != "" || enrollment.Scope != "" {
			t.Errorf("connect did not retain the existing registration: %s", got.Registration.RunnerID)
		}
		if !strings.Contains(stderr.String(), fmt.Sprintf("Runner name: %q", wantName)) {
			t.Errorf("kept runner name was not reported as %q", wantName)
		}
		if existing == wantName && updated != nil {
			t.Errorf("unchanged name triggered an update: %+v", updated)
		}
		if existing != wantName && (len(updated) != 2 || updated["display_name"] != wantName || updated["expected_revision"] != float64(7)) {
			t.Errorf("routing request = %+v, want only the name %q and expected revision 7", updated, wantName)
		}
		return
	}
	if registeredInput.name != wantName || !strings.Contains(stderr.String(), fmt.Sprintf("Runner name: %q", wantName)) {
		t.Errorf("registered name = %q, want %q and a terminal notice", registeredInput.name, wantName)
	}
	if enrollment.Scope != "projects" || !slices.Equal(enrollment.ProjectIDs, []tracker.ProjectID{"prj_approved"}) {
		t.Fatalf("enrollment scope = %q projects = %v, want the approved project only", enrollment.Scope, enrollment.ProjectIDs)
	}
	if got.RunnerScope != "projects" || !strings.Contains(strings.Join(got.Warnings, "\n"), "do not include example-repo") {
		t.Fatalf("runner scope = %q warnings = %v, want approved scope and an unserved project warning", got.RunnerScope, got.Warnings)
	}
	if registeredInput.token != "det_enroll_secret" || registeredInput.organization != "org_example" {
		t.Fatalf("unexpected registration input: %+v", registeredInput)
	}
	if boundRepository != "example-org/example-repo" {
		t.Fatalf("bound repository = %q, want example-org/example-repo", boundRepository)
	}
}

func TestConnectOAuthCallbackPage(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		edit    func(url.Values)
		status  int
		title   string
		message string
		wantErr string
	}{
		{"success", func(url.Values) {}, http.StatusOK, "Approval received", "Return to your terminal to finish connecting.", ""},
		{"cancelled", func(q url.Values) { q.Set("error", "access_denied") }, http.StatusOK, "Approval cancelled", "You can close this tab and return to your terminal.", "sign-in cancelled"},
		{"wrong state", func(q url.Values) { q.Set("state", "wrong-state") }, http.StatusBadRequest, "This approval could not be completed", "You can close this tab and return to your terminal.", ""},
		{"wrong issuer", func(q url.Values) { q.Set("iss", "https://other.example.test") }, http.StatusBadRequest, "This approval could not be completed", "You can close this tab and return to your terminal.", ""},
		{"no code", func(q url.Values) { q.Del("code") }, http.StatusBadRequest, "This approval could not be completed", "You can close this tab and return to your terminal.", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newConnectApprovalTestCloud(t)
			client := server.Client()

			openBrowser := func(ctx context.Context, rawURL string) error {
				auth, err := url.Parse(rawURL)
				if err != nil {
					t.Fatal(err)
				}
				callback, err := url.Parse(auth.Query().Get("redirect_uri"))
				if err != nil {
					t.Fatal(err)
				}
				valid := url.Values{"code": {"example-code"}, "state": {auth.Query().Get("state")}, "iss": {server.URL}, "runner_scope": {"projects"}}
				query := maps.Clone(valid)
				test.edit(query)
				callback.RawQuery = query.Encode()
				resp := fetchConnectApprovalPage(t, ctx, client, callback.String())
				if resp.status != test.status || !strings.HasPrefix(resp.contentType, "text/html") {
					t.Errorf("callback status = %d, content type = %q", resp.status, resp.contentType)
				}
				for _, want := range []string{test.title, test.message, "prefers-color-scheme: light", `viewBox="0 0 100 100"`} {
					if !strings.Contains(resp.body, want) {
						t.Errorf("callback page missing %q", want)
					}
				}
				if test.status == http.StatusBadRequest {
					callback.RawQuery = valid.Encode()
					if good := fetchConnectApprovalPage(t, ctx, client, callback.String()); good.status != http.StatusOK {
						t.Errorf("valid callback after invalid callback returned %d", good.status)
					}
				}
				return nil
			}
			token, err := connectOAuthLogin(t.Context(), client, server.URL, "example-host", isolation.Sandbox, "", false, openBrowser, nil, io.Discard)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("approval error = %v, want %q", err, test.wantErr)
				}
			} else if err != nil || token.RunnerScope != "projects" {
				t.Fatalf("approval scope = %q, error = %v", token.RunnerScope, err)
			}
		})
	}
}

func TestConnectOAuthApprovalTimeout(t *testing.T) {
	t.Parallel()
	server := newConnectApprovalTestCloud(t)
	newTimer := func(delay time.Duration) *time.Timer {
		if delay != 10*time.Minute {
			t.Errorf("approval wait = %s, want 10m", delay)
		}
		return time.NewTimer(0)
	}
	_, err := connectOAuthLogin(t.Context(), server.Client(), server.URL, "example-host", isolation.Sandbox, "", true, nil, newTimer, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "approval was not received") || !strings.Contains(err.Error(), "Run detent connect again") {
		t.Fatalf("approval timeout error = %v", err)
	}
}

func newConnectApprovalTestCloud(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/register":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(oauth.Client{ID: "oauth_client_example"})
		case "/oauth/token":
			if r.FormValue("code") != "example-code" {
				http.Error(w, "unexpected code", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(oauth.TokenResponse{AccessToken: "example-token", OrganizationID: "org_example", RunnerScope: "projects", RunnerProjectIDs: []string{"prj_example"}})
		case "/organizations/org_example/api/v2/organizations/org_example/runner-enrollments":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "example-enrollment"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

type connectApprovalPage struct {
	status      int
	contentType string
	body        string
}

func fetchConnectApprovalPage(t *testing.T, ctx context.Context, client *http.Client, address string) connectApprovalPage {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return connectApprovalPage{resp.StatusCode, resp.Header.Get("Content-Type"), string(body)}
}

func TestConnectRefusesSilentNativeTrustedFallback(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	cmd := newConnectCommandWithDeps(connectDeps{
		version:   "v1.0.0",
		goos:      "linux",
		lookupEnv: func(string) string { return "" },
		hostname:  func() (string, error) { return "build-box", nil },
		probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
			return isolation.Report{"claude": {"native-trusted"}}, nil
		},
		interactive: func(io.Reader) bool { return false },
	})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--url", "https://cloud.detent.build"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "--isolation-tier native-trusted") {
		t.Fatalf("err = %v, want explicit native-trusted opt-in error", err)
	}
}

func TestLinkConnectProjectReusesExisting(t *testing.T) {
	t.Parallel()
	createCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]string{
					{"id": "prj_existing", "name": "example-repo", "repository": "example-org/example-repo"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects":
			createCalled = true
			http.Error(w, "should not create duplicate", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects/prj_existing/integration":
			_ = json.NewEncoder(w).Encode(map[string]string{"revision": "2", "checkout_repository": "example-org/example-repo"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	id, err := linkConnectProject(t.Context(), server.Client(), server.URL+"/organizations/org_example", "org_example", "oauth_access_test", "example-repo", "example-org/example-repo")
	if err != nil {
		t.Fatalf("linkConnectProject() error = %v", err)
	}
	if id != "prj_existing" {
		t.Fatalf("project id = %q, want prj_existing", id)
	}
	if createCalled {
		t.Fatal("POST /projects was called when matching project already existed")
	}

	t.Run("bind_200_with_truncated_body_succeeds", func(t *testing.T) {
		bindServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"projects": []map[string]string{
						{"id": "prj_existing", "name": "example-repo"},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects/prj_existing/integration":
				_ = json.NewEncoder(w).Encode(map[string]string{"revision": "2"})
			case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/projects/prj_existing/onboarding/repository":
				w.Header().Set("Content-Length", "1024")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{"))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				if hijacker, ok := w.(http.Hijacker); ok {
					if conn, _, err := hijacker.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer bindServer.Close()

		gotID, err := linkConnectProject(t.Context(), bindServer.Client(), bindServer.URL+"/organizations/org_example", "org_example", "oauth_access_test", "example-repo", "example-org/example-repo")
		if err != nil {
			t.Fatalf("linkConnectProject() error = %v, want nil on 200 response", err)
		}
		if gotID != "prj_existing" {
			t.Fatalf("project id = %q, want prj_existing", gotID)
		}
	})
}

func TestDetectAndSelectConnectProviders(t *testing.T) {
	t.Parallel()
	found := detectConnectProviders(t.Context(), func(_ context.Context, name string, args ...string) bool {
		if name == "opencode" && len(args) == 1 && args[0] == "--version" {
			return true
		}
		if name == "agy" && len(args) == 1 && args[0] == "--version" {
			return true
		}
		return false
	})
	if len(found) != 2 || found[0] != "agy" || found[1] != "opencode" {
		t.Fatalf("detectConnectProviders() = %v, want [agy opencode]", found)
	}

	var out bytes.Buffer
	picked := selectConnectProvider("", found, true, strings.NewReader("2\n"), &out)
	if picked != "opencode" {
		t.Fatalf("selectConnectProvider(2) = %q, want opencode", picked)
	}
	if single := selectConnectProvider("", []string{"opencode"}, true, strings.NewReader(""), &out); single != "opencode" {
		t.Fatalf("selectConnectProvider(single) = %q, want opencode", single)
	}
}

func TestPrepareConnectExistingRunner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		existingOrg        tracker.OrganizationID
		corruptIdentity    bool
		probeStatus        int
		interactive        bool
		stdin              string
		opts               connectOptions
		identityScope      string
		identityProjects   []tracker.ProjectID
		hubScope           string
		hubProjects        []tracker.ProjectID
		approved           connectRunnerScope
		wantAction         existingRunnerAction
		wantErrContains    string
		wantIdentityBacked bool
		wantConfigBacked   bool
		wantWarning        string
	}{
		{
			name:               "expired interactive default yes backs up identity",
			existingOrg:        "org_example",
			probeStatus:        http.StatusUnauthorized,
			interactive:        true,
			stdin:              "\n",
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "expired interactive no cancels",
			existingOrg:        "org_example",
			probeStatus:        http.StatusUnauthorized,
			interactive:        true,
			stdin:              "n\n",
			wantErrContains:    "cancelled",
			wantIdentityBacked: false,
		},
		{
			name:               "expired non-interactive without force fails with hint",
			existingOrg:        "org_example",
			probeStatus:        http.StatusUnauthorized,
			interactive:        false,
			wantErrContains:    "detent connect --force",
			wantIdentityBacked: false,
		},
		{
			name:               "expired with --yes backs up identity",
			existingOrg:        "org_example",
			probeStatus:        http.StatusUnauthorized,
			interactive:        false,
			opts:               connectOptions{yes: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "expired with --force backs up identity",
			existingOrg:        "org_example",
			probeStatus:        http.StatusUnauthorized,
			interactive:        false,
			opts:               connectOptions{force: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "active interactive default no keeps existing runner",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			interactive:        true,
			stdin:              "\n",
			wantAction:         existingRunnerKeep,
			wantIdentityBacked: false,
		},
		{
			name:               "active interactive yes replaces runner",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			interactive:        true,
			stdin:              "y\n",
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "active with --yes keeps existing runner with hint",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			interactive:        false,
			opts:               connectOptions{yes: true},
			wantAction:         existingRunnerKeep,
			wantIdentityBacked: false,
			wantWarning:        "--force",
		},
		{
			name:               "active organization runner re-registers for approved projects",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "organization",
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_first"}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "active project runner re-registers for approved organization",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "projects",
			identityProjects:   []tracker.ProjectID{"prj_first"},
			approved:           connectRunnerScope{scope: "organization", projects: []string{}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "active project runner re-registers for different approved projects",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "projects",
			identityProjects:   []tracker.ProjectID{"prj_first"},
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_second"}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "runner widened in the Hub re-registers for approved projects",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "projects",
			identityProjects:   []tracker.ProjectID{"prj_first"},
			hubScope:           "organization",
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_first"}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "project runner the Hub does not describe re-registers for approved projects",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "projects",
			identityProjects:   []tracker.ProjectID{"prj_first"},
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_first"}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "unverifiable organization runner is replaced for approved projects",
			existingOrg:        "org_example",
			probeStatus:        http.StatusServiceUnavailable,
			opts:               connectOptions{yes: true},
			identityScope:      "organization",
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_first"}, explicit: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "active project runner with the approved projects is kept",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			opts:               connectOptions{yes: true},
			identityScope:      "projects",
			identityProjects:   []tracker.ProjectID{"prj_first", "prj_second"},
			hubScope:           "projects",
			hubProjects:        []tracker.ProjectID{"prj_first", "prj_second"},
			approved:           connectRunnerScope{scope: "projects", projects: []string{"prj_second", "prj_first"}, explicit: true},
			wantAction:         existingRunnerKeep,
			wantIdentityBacked: false,
		},
		{
			name:               "active with --force replaces runner",
			existingOrg:        "org_example",
			probeStatus:        http.StatusOK,
			interactive:        false,
			opts:               connectOptions{force: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
		{
			name:               "different org interactive default no cancels",
			existingOrg:        "org_other",
			interactive:        true,
			stdin:              "\n",
			wantErrContains:    "cancelled",
			wantIdentityBacked: false,
			wantConfigBacked:   false,
		},
		{
			name:               "different org interactive yes backs up identity and config",
			existingOrg:        "org_other",
			interactive:        true,
			stdin:              "y\n",
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
			wantConfigBacked:   true,
		},
		{
			name:               "different org with --yes refuses without --force",
			existingOrg:        "org_other",
			interactive:        false,
			opts:               connectOptions{yes: true},
			wantErrContains:    "detent connect --force",
			wantIdentityBacked: false,
			wantConfigBacked:   false,
		},
		{
			name:               "different org with --force backs up identity and config",
			existingOrg:        "org_other",
			interactive:        false,
			opts:               connectOptions{force: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
			wantConfigBacked:   true,
		},
		{
			name:               "corrupt identity with --force backs up identity",
			corruptIdentity:    true,
			interactive:        false,
			opts:               connectOptions{force: true},
			wantAction:         existingRunnerProceed,
			wantIdentityBacked: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var wantRunnerID string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runners/"+wantRunnerID {
					status := tc.probeStatus
					if status == 0 {
						status = http.StatusOK
					}
					w.WriteHeader(status)
					if tc.hubScope != "" {
						_ = json.NewEncoder(w).Encode(runnerauth.Identity{Scope: tc.hubScope, ProjectIDs: tc.hubProjects})
					}
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()

			dir := filepath.Join(t.TempDir(), "runner")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir runner dir: %v", err)
			}
			cfgPath := filepath.Join(dir, "global.yaml")
			idPath := filepath.Join(dir, "identity.json")
			orgURL := server.URL + "/organizations/org_example"

			if tc.corruptIdentity {
				if err := os.WriteFile(idPath, []byte("{not-json"), 0o600); err != nil {
					t.Fatalf("write corrupt identity: %v", err)
				}
			} else {
				existingHubURL := server.URL + "/organizations/" + string(tc.existingOrg)
				file, err := runnerauth.Initialize(idPath, existingHubURL)
				if err != nil {
					t.Fatalf("init identity: %v", err)
				}
				wantRunnerID = file.Identity.RunnerID
				file.Identity.OrganizationID = tc.existingOrg
				file.Identity.Scope, file.Identity.ProjectIDs = tc.identityScope, tc.identityProjects
				if err := runnerauth.Save(idPath, file); err != nil {
					t.Fatalf("save identity: %v", err)
				}
				cfgBody := "client:\n  hub_url: " + existingHubURL + "\n  organization_id: " + string(tc.existingOrg) + "\n  identity_file: " + idPath + "\n"
				if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
					t.Fatalf("write config: %v", err)
				}
			}

			var errOut bytes.Buffer
			deps := connectDeps{
				interactive: func(io.Reader) bool { return tc.interactive },
				resolvePaths: func(string, string) (runnerPaths, error) {
					return runnerPaths{config: cfgPath, identity: idPath, workspaces: filepath.Join(dir, "ws")}, nil
				},
			}
			opts := tc.opts
			opts.capacity = 1

			action, reg, warnings, err := prepareConnectExistingRunner(
				t.Context(),
				server.Client(),
				deps,
				opts,
				tc.approved,
				nil,
				orgURL,
				"org_example",
				"Example Org",
				"build-box",
				strings.NewReader(tc.stdin),
				&errOut,
			)

			if tc.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrContains)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error = %v", err)
				}
				if action != tc.wantAction {
					t.Fatalf("action = %v, want %v", action, tc.wantAction)
				}
				if tc.wantAction == existingRunnerKeep && reg.RunnerID != wantRunnerID {
					t.Fatalf("kept runner id = %q, want %q", reg.RunnerID, wantRunnerID)
				}
				if tc.wantWarning != "" {
					joined := strings.Join(warnings, "\n")
					if !strings.Contains(joined, tc.wantWarning) {
						t.Fatalf("warnings = %v, want substring %q", warnings, tc.wantWarning)
					}
				}
			}

			_, idErr := os.Lstat(idPath)
			_, idBakErr := os.Lstat(idPath + ".bak")
			if tc.wantIdentityBacked {
				if !os.IsNotExist(idErr) || idBakErr != nil {
					t.Fatalf("expected identity backed up (origErr=%v, bakErr=%v)", idErr, idBakErr)
				}
			} else if idErr != nil {
				t.Fatalf("expected identity preserved, got err=%v", idErr)
			}

			if !tc.corruptIdentity {
				_, cfgErr := os.Lstat(cfgPath)
				_, cfgBakErr := os.Lstat(cfgPath + ".bak")
				if tc.wantConfigBacked {
					if !os.IsNotExist(cfgErr) || cfgBakErr != nil {
						t.Fatalf("expected config backed up (origErr=%v, bakErr=%v)", cfgErr, cfgBakErr)
					}
				} else if cfgErr != nil {
					t.Fatalf("expected config preserved, got err=%v", cfgErr)
				}
			}
		})
	}

	t.Run("probe_200_with_truncated_body_stays_active", func(t *testing.T) {
		probeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer probeServer.Close()

		state, _, _ := probeExistingRunnerIdentity(
			t.Context(),
			probeServer.Client(),
			probeServer.URL+"/organizations/org_example",
			"org_example",
			runnerauth.File{
				Identity:   runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: "rnr_active"}},
				Credential: "cred_test",
			},
		)
		if state != existingRunnerActive {
			t.Fatalf("probeExistingRunnerIdentity() = %v, want existingRunnerActive", state)
		}
	})

	t.Run("confirm_prompt_write_failure_returns_false", func(t *testing.T) {
		if confirmConnectPrompt(strings.NewReader("\n"), errWriter{}, "Continue? [Y/n] ") {
			t.Fatal("confirmConnectPrompt() = true on prompt write error, want false")
		}
	})
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestConnectKeepsWorkingIdentityWhenApprovedScopeCannotBeApplied(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		tokenScope string
		noProjects bool
		wantErr    string
	}{
		{name: "enrollment refused after backup", tokenScope: "projects", wantErr: "previous registration was kept"},
		{name: "token omits the approved choice", wantErr: "was not returned by Detent Cloud"},
		{name: "token names no approved project", tokenScope: "projects", noProjects: true, wantErr: "unusable project choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "runner")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfgPath, idPath := filepath.Join(dir, "global.yaml"), filepath.Join(dir, "identity.json")
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/oauth/register":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(oauth.Client{ID: "oauth_client_test"})
				case r.URL.Path == "/oauth/token":
					response := oauth.TokenResponse{AccessToken: "oauth_access_test", OrganizationID: "org_example", OrganizationURL: server.URL + "/organizations/org_example", RunnerScope: tc.tokenScope}
					if tc.tokenScope == "projects" && !tc.noProjects {
						response.RunnerProjectIDs = []string{"prj_approved"}
					}
					_ = json.NewEncoder(w).Encode(response)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/runners/"):
					w.WriteHeader(http.StatusOK)
				default:
					http.Error(w, "refused", http.StatusForbidden)
				}
			}))
			defer server.Close()

			hubURL := server.URL + "/organizations/org_example"
			file, err := runnerauth.Initialize(idPath, hubURL)
			if err != nil {
				t.Fatalf("init identity: %v", err)
			}
			file.Identity.OrganizationID, file.Identity.Scope = "org_example", "organization"
			if err := runnerauth.Save(idPath, file); err != nil {
				t.Fatalf("save identity: %v", err)
			}
			want, err := os.ReadFile(idPath)
			if err != nil {
				t.Fatal(err)
			}

			httpClient := server.Client()
			var stderr bytes.Buffer
			cmd := newConnectCommandWithDeps(connectDeps{
				version:    "v1.0.0",
				goos:       "darwin",
				lookupEnv:  func(string) string { return "" },
				httpClient: httpClient,
				hostname:   func() (string, error) { return "build-box", nil },
				probe: func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem) {
					return isolation.Report{"claude": {"sandbox", "native-trusted"}}, nil
				},
				resolvePaths: func(string, string) (runnerPaths, error) {
					return runnerPaths{config: cfgPath, identity: idPath, workspaces: filepath.Join(dir, "ws")}, nil
				},
				openBrowser: func(ctx context.Context, rawURL string) error {
					parsed, err := url.Parse(rawURL)
					if err != nil {
						return err
					}
					callback, err := url.Parse(parsed.Query().Get("redirect_uri"))
					if err != nil {
						return err
					}
					callback.RawQuery = url.Values{"code": {"auth_code_123"}, "state": {parsed.Query().Get("state")}, "runner_scope": {"projects"}}.Encode()
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), nil)
					if err != nil {
						return err
					}
					go func() {
						if resp, err := httpClient.Do(req); err == nil {
							_ = resp.Body.Close()
						}
					}()
					return nil
				},
			})
			cmd.SetOut(io.Discard)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"--url", server.URL, "--yes", "--no-project"})

			err = cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("connect error = %v, want substring %q\nstderr: %s", err, tc.wantErr, stderr.String())
			}
			got, err := os.ReadFile(idPath)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("working identity changed after a failed connect: err=%v\nstderr: %s", err, stderr.String())
			}
		})
	}
}
