package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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

func TestConnectCommandEndToEnd(t *testing.T) {
	t.Parallel()
	var (
		mu              sync.Mutex
		registeredName  string
		registeredScope string
		boundRepository string
		registeredInput connectRegisterInput
	)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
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
			})
		case r.Method == http.MethodPost && r.URL.Path == "/organizations/org_example/api/v2/organizations/org_example/runner-enrollments":
			if r.Header.Get("Authorization") != "Bearer oauth_access_test" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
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

	httpClient := server.Client()
	var stdout, stderr bytes.Buffer
	var format string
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
			redirect := parsed.Query().Get("redirect_uri")
			state := parsed.Query().Get("state")
			cbURL, err := url.Parse(redirect)
			if err != nil {
				return err
			}
			q := cbURL.Query()
			q.Set("code", "auth_code_123")
			q.Set("state", state)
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
	cmd.SetArgs([]string{"--url", server.URL, "--yes", "--format", "json"})

	if err := cmd.ExecuteContext(t.Context()); err != nil {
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
	if !strings.Contains(registeredName, "build-box") {
		t.Fatalf("registered client name = %q, want hostname", registeredName)
	}
	if registeredScope != oauth.ScopeCLI {
		t.Fatalf("registered scope = %q, want %q", registeredScope, oauth.ScopeCLI)
	}
	if registeredInput.token != "det_enroll_secret" || registeredInput.organization != "org_example" {
		t.Fatalf("unexpected registration input: %+v", registeredInput)
	}
	if boundRepository != "example-org/example-repo" {
		t.Fatalf("bound repository = %q, want example-org/example-repo", boundRepository)
	}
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

		state := probeExistingRunnerIdentity(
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
