package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestTokenAuthenticatedRemoteRunnerPollsAndDeliversNonBlockingHeartbeat(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping remote runner poller integration test in -short mode")
	}
	t.Setenv("DETENT_TEST_TOKEN_POLL_TOKEN", "worker-token")
	const secret = "sentinel-token-runner-catalog-secret-778899"

	for _, tc := range []struct {
		name                string
		cloudWorkflow       bool
		failCatalog         bool
		failCapacity        bool
		invalidCapacityFile bool
	}{
		{name: "catalog succeeds", failCatalog: false},
		{name: "cloud workflow only polls and reports backend", cloudWorkflow: true},
		{name: "catalog response error keeps heartbeat healthy and redacted", failCatalog: true},
		{name: "both catalog and capacity fail on only backend keeps heartbeat healthy and logs once", failCatalog: true, failCapacity: true},
		{name: "invalid capacity file while initial workflow discovery pending preserves heartbeat and claim semantics", invalidCapacityFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignore := goleak.IgnoreCurrent()
			t.Cleanup(func() {
				if transport, ok := http.DefaultTransport.(*http.Transport); ok {
					transport.CloseIdleConnections()
				}
				goleak.VerifyNone(t, ignore)
			})
			var logMu sync.Mutex
			var logBuf bytes.Buffer
			prevLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, nil)))
			t.Cleanup(func() { slog.SetDefault(prevLogger) })

			root := t.TempDir()
			invalidCapacityPath := ""
			if tc.invalidCapacityFile {
				invalidCapacityPath = filepath.Join(root, "invalid-provider-capacity.json")
				if err := os.WriteFile(invalidCapacityPath, []byte("not-json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			workflowPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
			projectWorkdir := ""
			wantBackend := "codex"
			var cloudMarkdown string
			if tc.cloudWorkflow {
				wantBackend = "codex-cloud"
				cloudMarkdown = "---\nagents:\n  backends:\n    - id: codex-cloud\n      kind: codex\n  routes:\n    - name: default\n      default: true\n      backend: codex-cloud\n      model: gpt-cloud-route\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\nCloud instructions.\n"
			} else {
				projectWorkdir = filepath.Join(root, "repo")
				if err := os.MkdirAll(filepath.Join(projectWorkdir, ".git"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(workflowPath, []byte("---\nagent:\n  backends:\n    - id: codex\n      kind: codex\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var hbMu sync.Mutex
			var received [][]providercapacity.Report
			var heartbeater remoterunner.Heartbeater
			var schedulingSource orchestrator.SchedulingSource
			var projectFetches atomic.Int32
			var holdAfterProjectFetch atomic.Int32
			holdAfterProjectFetch.Store(math.MaxInt32)
			releaseProject := make(chan struct{})
			var releaseProjectOnce sync.Once
			t.Cleanup(func() { releaseProjectOnce.Do(func() { close(releaseProject) }) })
			hbReceived := make(chan struct{}, 8)
			hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"protocol_majors":       []int{2},
						"event_schema_versions": []int{1},
						"features":              []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeProviderCapacityCapability},
					})
				case r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test":
					n := projectFetches.Add(1)
					if tc.cloudWorkflow && n > holdAfterProjectFetch.Load() {
						select {
						case <-releaseProject:
						case <-r.Context().Done():
							return
						}
					}
					_ = json.NewEncoder(w).Encode(tracker.NativeProject{Profile: "native", WorkflowMarkdown: cloudMarkdown})
				case strings.HasSuffix(r.URL.Path, "/policy"), strings.HasSuffix(r.URL.Path, "/policy/observed"):
					_ = json.NewEncoder(w).Encode(map[string]any{})
				case strings.HasSuffix(r.URL.Path, "/work-items"):
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
				case strings.HasSuffix(r.URL.Path, "/claims"):
					_ = json.NewEncoder(w).Encode(map[string]any{"claims": []any{}})
				case strings.HasSuffix(r.URL.Path, "/heartbeat"), strings.HasSuffix(r.URL.Path, "/machines/register"):
					var body struct {
						ProviderReports []providercapacity.Report `json:"provider_reports"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode heartbeat: %v", err)
					}
					hbMu.Lock()
					received = append(received, body.ProviderReports)
					hbMu.Unlock()
					select {
					case hbReceived <- struct{}{}:
					default:
					}
					_ = json.NewEncoder(w).Encode(map[string]any{})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hubServer.Close)

			catalogStarted := make(chan struct{})
			releaseCatalog := make(chan struct{})
			pollDone := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(releaseCatalog) }) })

			ticks := make(chan time.Time, 4)
			controller := NewShutdownController()

			cfg := BootConfig{
				Mode:                  BootModeRunning,
				Headless:              true,
				Version:               "test",
				Shutdown:              controller,
				Runner:                &workflowStartupRunner{started: make(chan struct{}, 1)},
				ConnectorFactory:      func(workflowconfig.Config) (connector.Connector, error) { return fakehub.New(fakehub.Config{}), nil },
				remoteHeartbeatTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
				providerPollBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
					return fakePollerCatalogAndCapacityBackend{
						account: "codex-home",
						list: func(ctx context.Context, _ runner.AgentProcessRequest) ([]runner.AgentModel, error) {
							select {
							case <-catalogStarted:
							default:
								close(catalogStarted)
							}
							select {
							case <-releaseCatalog:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							if tc.failCatalog {
								return nil, &codex.ResponseError{
									Request: "model/list",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							}
							return []runner.AgentModel{{ID: "gpt-token-runner", Model: "gpt-token-runner"}}, nil
						},
						read: func(context.Context) (runner.CapacityObservation, error) {
							defer func() {
								select {
								case <-pollDone:
								default:
									close(pollDone)
								}
							}()
							if tc.failCapacity {
								return runner.CapacityObservation{}, &codex.ResponseError{
									Request: "account/rateLimits/read",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							}
							now := time.Now().UTC()
							pct := 15.0
							return runner.CapacityObservation{
								Billing: "subscription",
								RateLimits: &telemetry.RateLimits{
									Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
								},
							}, nil
						},
					}, nil
				},
				Global: globalconfig.Config{
					Path:   filepath.Join(root, "global.yaml"),
					Global: globalconfig.Settings{MaxConcurrentAgents: 2},
					Client: globalconfig.HubClient{
						URL:                      hubServer.URL,
						TokenEnvironment:         "DETENT_TEST_TOKEN_POLL_TOKEN",
						OrganizationID:           "org_test",
						NativeProjects:           map[string]string{"native": "prj_test"},
						HeartbeatIntervalSeconds: 1,
						ProviderCapacityFile:     invalidCapacityPath,
					},
					Projects: []globalconfig.Project{{ID: "native", Workflow: workflowPath, Workdir: projectWorkdir, Weight: 1}},
				},
			}

			claimReq := orchestrator.SchedulingRequest{
				ProjectID:      "native",
				CandidateLimit: 1,
				Policy: policy.Descriptor{
					SourceRevision: strings.Repeat("a", 40),
					SourceDigest:   policy.Digest([]byte("source")),
					ConfigDigest:   policy.Digest([]byte("config")),
					Gates: policy.Gates{
						Kind:           "human_review",
						PlanReview:     "human",
						PlanStopDigest: policy.Digest([]byte("stop")),
						MergeMethod:    "squash",
					},
				}.WithID(),
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- startRemoteRunner(ctx, cfg, func(ctx context.Context, g globalconfig.Config, version string, opts ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
					if len(opts) > 0 {
						opts[0].workspaceSupport = testWorkspaceSupport
					}
					src, err := newHubScheduling(ctx, g, version, opts...)
					if err == nil {
						hbMu.Lock()
						schedulingSource = src
						if hb, ok := src.(remoterunner.Heartbeater); ok {
							heartbeater = hb
						}
						hbMu.Unlock()
						if tc.cloudWorkflow {
							// On a Cloud-only workflow registry miss (manager is not yet populated),
							// heartbeat construction must not block on ProjectWorkflowMarkdown.
							// Allow Negotiate's single project check on the initial heartbeat, and hold
							// any additional project fetch (such as ProjectWorkflowMarkdown).
							beforeHB := projectFetches.Load()
							holdAfterProjectFetch.Store(beforeHB + 1)
							if hb, ok := src.(remoterunner.Heartbeater); ok {
								if hbErr := hb.Heartbeat(ctx); hbErr != nil {
									t.Errorf("Heartbeat() on Cloud-only registry miss while project response held = %v, want nil", hbErr)
								}
								if got := projectFetches.Load(); got != beforeHB+1 {
									t.Errorf("Heartbeat() triggered %d Hub project fetches on registry miss, want %d (Negotiate only, 0 from provider reports)", got-beforeHB, 1)
								}
							}
							releaseProjectOnce.Do(func() { close(releaseProject) })
						} else if hb, ok := src.(remoterunner.Heartbeater); ok {
							if hbErr := hb.Heartbeat(ctx); hbErr != nil {
								t.Errorf("Heartbeat() before first configuration snapshot = %v, want nil", hbErr)
							}
							if _, claimErr := src.FetchCandidateIssues(ctx, claimReq); !errors.Is(claimErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
								t.Errorf("FetchCandidateIssues() before first configuration snapshot = %v, want ErrSchedulingUnavailable wrapping ErrCatalogUnavailable", claimErr)
							}
						}
					}
					return src, err
				})
			}()
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(releaseCatalog) })
				cancel()
				<-done
			})

			select {
			case <-catalogStarted:
			case err := <-done:
				t.Fatalf("startRemoteRunner exited before startup poll began: %v", err)
			case <-ctx.Done():
				t.Fatal("timed out waiting for startup catalog poll")
			}

			ticks <- time.Now()
			select {
			case <-hbReceived:
			case err := <-done:
				t.Fatalf("startRemoteRunner exited before initial heartbeat: %v", err)
			case <-ctx.Done():
				t.Fatal("timed out waiting for non-blocking heartbeat")
			}

			// While first Codex catalog discovery is still pending, periodic heartbeats succeed with no
			// advertised codex report, while a claim requiring the catalog sees ErrCatalogUnavailable.
			hbMu.Lock()
			pendingBatches := slices.Clone(received)
			hb := heartbeater
			sched := schedulingSource
			hbMu.Unlock()
			for _, batch := range pendingBatches {
				if len(batch) != 0 {
					t.Fatalf("pending discovery advertised provider reports = %+v, want none until discovery succeeds", batch)
				}
			}
			if hb == nil || sched == nil {
				t.Fatal("heartbeater or scheduling source not captured")
			}
			if err := hb.Heartbeat(ctx); err != nil {
				t.Fatalf("periodic Heartbeat() while catalog discovery pending = %v, want nil", err)
			}
			if !tc.cloudWorkflow {
				if _, claimErr := sched.FetchCandidateIssues(ctx, claimReq); !errors.Is(claimErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
					t.Fatalf("FetchCandidateIssues() while catalog discovery pending = %v, want ErrSchedulingUnavailable wrapping ErrCatalogUnavailable", claimErr)
				}
			}

			releaseOnce.Do(func() { close(releaseCatalog) })
			select {
			case <-pollDone:
			case <-ctx.Done():
				t.Fatal("timed out waiting for startup poll completion")
			}

			hbMu.Lock()
			beforePostPoll := len(received)
			hbMu.Unlock()

			testenv.WaitUntil(t, ctx, func() error {
				select {
				case ticks <- time.Now():
				default:
				}
				hbMu.Lock()
				defer hbMu.Unlock()
				if tc.failCatalog {
					if len(received) < beforePostPoll+2 {
						return errors.New("waiting for multiple post-poll heartbeats after catalog failure")
					}
					for _, batch := range received[beforePostPoll:] {
						if len(batch) != 0 {
							return errors.New("waiting for post-poll heartbeat without advertised provider_default after catalog failure")
						}
					}
					return nil
				}
				for _, batch := range received {
					for _, report := range batch {
						if report.Backend != wantBackend || report.Availability != "available" || len(report.UsageWindows) != 1 || firstPercent(report.UsageWindows) != 15 {
							continue
						}
						if !slices.Contains(report.Models, "gpt-token-runner") {
							continue
						}
						if tc.cloudWorkflow && !slices.Contains(report.Models, "gpt-cloud-route") {
							continue
						}
						return nil
					}
				}
				return errors.New("waiting for token-authenticated runner heartbeat with polled availability")
			})

			if !tc.failCatalog && !tc.cloudWorkflow {
				if _, claimErr := sched.FetchCandidateIssues(ctx, claimReq); errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
					t.Fatalf("FetchCandidateIssues() after catalog discovery succeeded still returned ErrCatalogUnavailable: %v", claimErr)
				}
			}

			if tc.failCatalog {
				for tick := range 2 {
					if err := hb.Heartbeat(ctx); err != nil {
						t.Fatalf("post-poll Heartbeat() tick %d = %v, want nil", tick+1, err)
					}
				}
			}

			cancel()
			<-done

			if tc.failCatalog || tc.failCapacity {
				logMu.Lock()
				logged := logBuf.String()
				logMu.Unlock()
				if got := strings.Count(logged, "Hub runner heartbeat failed"); got != 0 {
					t.Fatalf("probe failure caused %d heartbeat failure logs, want 0: %q", got, logged)
				}
				if strings.Contains(logged, secret) || strings.Contains(logged, "Bearer") {
					t.Fatalf("logs leaked ResponseError payload: %q", logged)
				}
				if !strings.Contains(logged, "backend=codex") || !strings.Contains(logged, "error=provider_rpc_error") {
					t.Fatalf("logs missing safe poller classification: %q", logged)
				}
				if got := strings.Count(logged, "provider status poll failed"); got != 1 {
					t.Fatalf("provider status poll failed log count = %d, want 1: %q", got, logged)
				}
			}
			if tc.invalidCapacityFile {
				logMu.Lock()
				logged := logBuf.String()
				logMu.Unlock()
				if got := strings.Count(logged, "Hub runner heartbeat failed"); got != 0 {
					t.Fatalf("invalid capacity file caused %d heartbeat failure logs, want 0: %q", got, logged)
				}
				if got := strings.Count(logged, "provider capacity file load failed"); got != 1 {
					t.Fatalf("provider capacity file load failed log count = %d, want 1: %q", got, logged)
				}
			}
		})
	}
}

func TestClaudeProfileConfigDirAndCapacityAccount(t *testing.T) {
	t.Run("extracts CLAUDE_CONFIG_DIR from configured command", func(t *testing.T) {
		lookup := func(key string) (string, bool) {
			if key == "HOME" {
				return "/users/example", true
			}
			return "", false
		}
		home := func() (string, error) { return "/users/example", nil }
		for _, tc := range []struct {
			name    string
			command string
			want    string
		}{
			{"plain command", "claude", ""},
			{"direct assignment", "CLAUDE_CONFIG_DIR=/opt/claude-work claude", "/opt/claude-work"},
			{"env prefix", "env CLAUDE_CONFIG_DIR=/opt/claude-work claude", "/opt/claude-work"},
			{"double quoted with env expansion", `CLAUDE_CONFIG_DIR="$HOME/claude work" claude`, "/users/example/claude work"},
			{"single quoted literal", `CLAUDE_CONFIG_DIR='$HOME/literal' claude`, "$HOME/literal"},
			{"tilde expansion", "CLAUDE_CONFIG_DIR=~/.claude-alt claude", "/users/example/.claude-alt"},
			{"last assignment wins", "CLAUDE_CONFIG_DIR=/opt/a CLAUDE_CONFIG_DIR=/opt/b claude", "/opt/b"},
			{"unrelated suffix ignored", "MY_CLAUDE_CONFIG_DIR=/opt/wrong claude", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := claudeConfigDirFromCommand(tc.command, lookup, home); got != tc.want {
					t.Fatalf("claudeConfigDirFromCommand(%q) = %q, want %q", tc.command, got, tc.want)
				}
			})
		}
	})

	t.Run("distinct Claude commands produce distinct CapacityAccount and isolate credentials from parent env", func(t *testing.T) {
		parentDir := t.TempDir()
		profileADir := t.TempDir()
		profileBDir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", parentDir)

		now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
		validExpiry := now.Add(time.Hour).UnixMilli()
		writeCreds := func(dir, token string) {
			t.Helper()
			raw := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, token, validExpiry)
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeCreds(parentDir, "tok-parent")
		writeCreds(profileADir, "tok-profile-a")
		writeCreds(profileBDir, "tok-profile-b")

		backendACfg := workflowconfig.AgentBackend{
			ID:      "claude-a",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("env CLAUDE_CONFIG_DIR=%q claude", profileADir),
		}
		backendBCfg := workflowconfig.AgentBackend{
			ID:      "claude-b",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR=%q claude", profileBDir),
		}
		builtA, err := buildClaudeAgentBackend(t.Context(), backendACfg.Command, backendACfg.ClaudeCodeOptions())
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(A): %v", err)
		}
		builtB, err := buildClaudeAgentBackend(t.Context(), backendBCfg.Command, backendBCfg.ClaudeCodeOptions())
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(B): %v", err)
		}
		readerA, ok := builtA.(runner.AgentCapacityReader)
		if !ok {
			t.Fatalf("builtA does not implement AgentCapacityReader")
		}
		readerB, ok := builtB.(runner.AgentCapacityReader)
		if !ok {
			t.Fatalf("builtB does not implement AgentCapacityReader")
		}
		if got := readerA.CapacityAccount(); got != profileADir {
			t.Fatalf("readerA.CapacityAccount() = %q, want %q", got, profileADir)
		}
		if got := readerB.CapacityAccount(); got != profileBDir {
			t.Fatalf("readerB.CapacityAccount() = %q, want %q", got, profileBDir)
		}

		// Wrapper commands without CLAUDE_CONFIG_DIR= also get distinct cache keys.
		wrapA, err := buildClaudeAgentBackend(t.Context(), "/usr/local/bin/claude-profile-a", workflowconfig.ClaudeCodeOptions{})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(wrapA): %v", err)
		}
		wrapB, err := buildClaudeAgentBackend(t.Context(), "/usr/local/bin/claude-profile-b", workflowconfig.ClaudeCodeOptions{})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(wrapB): %v", err)
		}
		wrapKeyA := wrapA.(runner.AgentCapacityReader).CapacityAccount()
		wrapKeyB := wrapB.(runner.AgentCapacityReader).CapacityAccount()
		if wrapKeyA == "" || wrapKeyB == "" || wrapKeyA == wrapKeyB {
			t.Fatalf("wrapper CapacityAccount keys = (%q, %q), want distinct non-empty keys", wrapKeyA, wrapKeyB)
		}

		// End-to-end consecutive poll of both profiles hits the usage server once per profile
		// with each profile's own token rather than parentDir's token or a shared cache entry.
		resetA := now.Add(3 * time.Hour)
		resetB := now.Add(4 * time.Hour)
		var tokenCalls sync.Mutex
		seenTokens := make(map[string]int)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			tokenCalls.Lock()
			seenTokens[auth]++
			tokenCalls.Unlock()
			switch auth {
			case "Bearer tok-profile-a":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":25,"resets_at":"` + resetA.Format(time.RFC3339) + `"}}`))
			case "Bearer tok-profile-b":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":80,"resets_at":"` + resetB.Format(time.RFC3339) + `"}}`))
			case "Bearer tok-parent":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":55,"resets_at":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}}`))
			default:
				http.Error(w, "unexpected token", http.StatusUnauthorized)
			}
		}))
		defer server.Close()

		httpClient := &http.Client{Transport: &http.Transport{}}
		t.Cleanup(httpClient.CloseIdleConnections)

		makeClaude := func(cfg workflowconfig.AgentBackend, email string) runner.AgentBackend {
			t.Helper()
			dir, known := claudeUsageConfigDir(cfg.Command)
			acc := dir
			if acc == "" {
				acc = workflowconfig.ProviderIdentity(cfg)
			}
			b, err := claudecode.NewAgentBackend(claudecode.Options{
				CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
					payload := fmt.Sprintf(`{"loggedIn":true,"authMethod":"claude.ai","email":%q}`, email)
					return exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$1"`, "sh", payload)
				},
				ConfigDir:               dir,
				CapacityAccount:         acc,
				UnknownCredentialSource: !known,
				UsageURL:                server.URL,
				HTTPClient:              httpClient,
				ReadKeychain:            func(context.Context, string) ([]byte, error) { return nil, errors.New("keychain disabled") },
				Now:                     func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}

		usage := &runner.ProviderUsage{}
		for _, profile := range []struct{ command, label string }{
			{"/usr/local/bin/claude-profile-a", "a@example.com"},
			{"/usr/local/bin/claude-profile-b", "b@example.com"},
		} {
			cfg := workflowconfig.AgentBackend{ID: filepath.Base(profile.command), Kind: workflowconfig.AgentBackendClaudeCode, Command: profile.command}
			if err := usage.PollProvider(t.Context(), cfg, makeClaude(cfg, profile.label), now); err != nil {
				t.Fatalf("PollProvider(%s): %v", cfg.ID, err)
			}
			snap := usage.Snapshot(cfg.ID)
			if snap.AccountLabel != profile.label || snap.Availability != "unknown" || len(snap.Windows) != 0 || !snap.ResetAt.IsZero() {
				t.Fatalf("unresolved wrapper %s snapshot = %+v", cfg.ID, snap)
			}
		}
		if err := usage.PollProvider(t.Context(), backendACfg, makeClaude(backendACfg, "a@example.com"), now); err != nil {
			t.Fatalf("PollProvider(A): %v", err)
		}
		if err := usage.PollProvider(t.Context(), backendBCfg, makeClaude(backendBCfg, "b@example.com"), now.Add(time.Second)); err != nil {
			t.Fatalf("PollProvider(B): %v", err)
		}

		tokenCalls.Lock()
		gotA := seenTokens["Bearer tok-profile-a"]
		gotB := seenTokens["Bearer tok-profile-b"]
		gotParent := seenTokens["Bearer tok-parent"]
		tokenCalls.Unlock()
		if gotA != 1 || gotB != 1 || gotParent != 0 {
			t.Fatalf("usage server token calls = (a:%d, b:%d, parent:%d), want (1, 1, 0)", gotA, gotB, gotParent)
		}

		snapA := usage.SnapshotForIdentity(backendACfg.ID, workflowconfig.ProviderIdentity(backendACfg))
		snapB := usage.SnapshotForIdentity(backendBCfg.ID, workflowconfig.ProviderIdentity(backendBCfg))
		if snapA.AccountLabel != "a@example.com" || firstPercent(snapA.Windows) != 25 || !snapA.Windows[0].ResetAt.Equal(resetA) {
			t.Fatalf("snapA = %+v, want a@example.com at 25%%", snapA)
		}
		if snapB.AccountLabel != "b@example.com" || firstPercent(snapB.Windows) != 80 || !snapB.Windows[0].ResetAt.Equal(resetB) {
			t.Fatalf("snapB = %+v, want b@example.com at 80%%", snapB)
		}
	})
}

type fakePollerCapacityBackend struct {
	account string
	read    func(context.Context) (runner.CapacityObservation, error)
}

func (fakePollerCapacityBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (b fakePollerCapacityBackend) CapacityAccount() string { return b.account }

func (b fakePollerCapacityBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.read(ctx)
}

type fakePollerCatalogAndCapacityBackend struct {
	account string
	list    func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error)
	read    func(context.Context) (runner.CapacityObservation, error)
}

func (fakePollerCatalogAndCapacityBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (b fakePollerCatalogAndCapacityBackend) ListModels(ctx context.Context, req runner.AgentProcessRequest) ([]runner.AgentModel, error) {
	return b.list(ctx, req)
}

func (b fakePollerCatalogAndCapacityBackend) CapacityAccount() string { return b.account }

func (b fakePollerCatalogAndCapacityBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.read(ctx)
}

type providercapacityReportView struct {
	availability string
	billing      string
	label        string
	resetAt      time.Time
	windows      int
	percent      float64
}

func findReportByBackend(t *testing.T, reports []providercapacity.Report, backend string) providercapacity.Report {
	t.Helper()
	for _, r := range reports {
		if r.Backend == backend {
			return r
		}
	}
	t.Fatalf("backend %q not found in reports %+v", backend, reports)
	return providercapacity.Report{}
}

func firstPercent(windows []providercapacity.UsageWindow) float64 {
	if len(windows) == 0 || windows[0].PercentUsed == nil {
		return -1
	}
	return *windows[0].PercentUsed
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type fakePollerNoopBackend struct{}

func (fakePollerNoopBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}
