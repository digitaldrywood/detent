package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hub"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
	"github.com/digitaldrywood/detent/internal/testutil/fakehubscheduling"
	"github.com/digitaldrywood/detent/internal/testutil/projectfixture"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
)

func TestHubRunnerDoesNotOpenLocalRuntimeState(t *testing.T) {
	for _, headless := range []bool{true, false} {
		for _, entry := range runnerBootEntries() {
			t.Run(fmt.Sprintf("headless=%t/%s", headless, entry.name), func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "detent.db")
				port := -1
				cfg := BootConfig{
					Mode: BootModeRunning, Headless: headless, Host: "127.0.0.1", Port: &port,
					RuntimeDBPath: path,
					Global: globalconfig.Config{Path: filepath.Join(root, "runner.yaml"),
						Global: globalconfig.Settings{MaxConcurrentAgents: 1},
						Client: globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_MISSING_WORKER_TOKEN"},
					},
				}
				t.Setenv("DETENT_TEST_MISSING_WORKER_TOKEN", "")
				if err := entry.boot(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "hub worker token") {
					t.Errorf("runner did not fail through Hub credential validation: %v", err)
				}
				for _, statePath := range []string{path, runtimeStoreLockPath(path), runtimeUpdateStatePath(cfg), detentupdate.RecoveryStatePath(cfg.Global.Path)} {
					if _, err := os.Stat(statePath); !os.IsNotExist(err) {
						t.Errorf("remote runner created local state %s: %v", statePath, err)
					}
				}
			})
		}
	}
}

func TestHubRunnerBootsWithoutLocalDatabase(t *testing.T) {
	for _, headless := range []bool{true, false} {
		for _, entry := range runnerBootEntries() {
			t.Run(fmt.Sprintf("headless=%t/%s", headless, entry.name), func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "detent.db")
				controller := NewShutdownController()
				cfg := BootConfig{
					Mode: BootModeRunning, Headless: headless, Version: "dev", RuntimeDBPath: path, Shutdown: controller,
					Global: globalconfig.Config{Path: filepath.Join(root, "runner.yaml"),
						Global: globalconfig.Settings{MaxConcurrentAgents: 1},
						Client: globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
					},
				}
				t.Setenv("DETENT_TEST_HUB_WORKER_TOKEN", "test-token")
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- entry.boot(ctx, cfg)
				}()
				t.Cleanup(func() { cancel(); <-done })
				testenv.WaitUntil(t, ctx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("runner stopped before activation: %v", err)
					default:
						return errors.New("runner has not activated")
					}
				})
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("remote runner opened a local database: %v", err)
				}
				if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
					t.Fatalf("remote runner opened a local database lock: %v", err)
				}
				if _, err := os.Stat(runtimeUpdateStatePath(cfg)); !os.IsNotExist(err) {
					t.Fatalf("remote runner persisted a local update receipt: %v", err)
				}
				if _, err := os.Stat(detentupdate.RecoveryStatePath(cfg.Global.Path)); !os.IsNotExist(err) {
					t.Fatalf("remote runner persisted local update recovery state: %v", err)
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("runner shutdown = %v, want cancellation after joining workers", err)
				}
			})
		}
	}
}

func runnerBootEntries() []struct {
	name string
	boot func(context.Context, BootConfig) error
} {
	return []struct {
		name string
		boot func(context.Context, BootConfig) error
	}{
		{name: "default boot", boot: defaultBoot},
		{name: "running boot", boot: startRunning},
		{name: "running dependencies", boot: func(ctx context.Context, cfg BootConfig) error {
			return startRunningWithDependencies(ctx, cfg, startRunningDependencies{})
		}},
	}
}

func TestRunnerRequiresHubBeforeLocalStartup(t *testing.T) {
	for _, headless := range []bool{true, false} {
		for _, entry := range runnerBootEntries() {
			for _, projectKind := range []string{"empty", "hub native", "unreadable"} {
				t.Run(fmt.Sprintf("headless=%t/%s/%s", headless, entry.name, projectKind), func(t *testing.T) {
					root := t.TempDir()
					var output bytes.Buffer
					port := -1
					cfg := BootConfig{
						Mode: BootModeRunning, Headless: headless, Host: "127.0.0.1", Port: &port,
						Output: &output, RuntimeDBPath: filepath.Join(root, "runtime.db"),
						Global: globalconfig.Config{Path: filepath.Join(root, "runner.yaml")},
					}
					if projectKind != "empty" {
						workflow := filepath.Join(root, "WORKFLOW.md")
						if projectKind == "hub native" {
							if err := os.WriteFile(workflow, []byte("---\ntracker:\n  kind: hub_native\n---\nWork the issue.\n"), 0o600); err != nil {
								t.Fatal(err)
							}
						}
						cfg.Global.Projects = []globalconfig.Project{{ID: "example", Workflow: workflow}}
					}
					err := entry.boot(t.Context(), cfg)
					problem := ProblemForError(err)
					if err == nil || problem.Code != "validation" || !strings.Contains(problem.Detail, "client.hub_url") {
						t.Errorf("startup error = %v, want Hub configuration validation before binding", err)
					}
					if !strings.Contains(problem.SuggestedFix, "enroll a runner") {
						t.Errorf("startup hint = %q, want Hub enrollment guidance", problem.SuggestedFix)
					}
					for _, path := range []string{cfg.RuntimeDBPath, runtimeStoreLockPath(cfg.RuntimeDBPath), runtimeUpdateStatePath(cfg), detentupdate.RecoveryStatePath(cfg.Global.Path)} {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Errorf("startup created local state %s: %v", path, err)
						}
					}
					if output.Len() != 0 {
						t.Errorf("startup announced a listener: %s", output.String())
					}
				})
			}
		}
	}
}

type runnerUpdateReceiptFailure struct {
	err error
}

func (s runnerUpdateReceiptFailure) Load() (*runnerauth.UpdateReceipt, error) {
	return nil, s.err
}

func (s runnerUpdateReceiptFailure) Save(*runnerauth.UpdateReceipt) error {
	return s.err
}

func TestHubRunnerUpdateUsesRemoteReceiptOwner(t *testing.T) {
	for _, headless := range []bool{true, false} {
		t.Run(fmt.Sprintf("headless=%t", headless), func(t *testing.T) {
			root := t.TempDir()
			cfg := BootConfig{Headless: headless, Version: "dev", Global: globalconfig.Config{
				Path:   filepath.Join(root, "runner.yaml"),
				Client: globalconfig.HubClient{URL: "https://hub.example.test"},
			}}
			ownerErr := errors.New("remote receipt unavailable")
			_, err := newRuntimeUpdateScheduler(t.Context(), cfg, nil, nil, nil, runnerUpdateReceiptFailure{err: ownerErr})
			if !errors.Is(err, ownerErr) {
				t.Fatalf("scheduler startup = %v, want remote receipt owner failure", err)
			}
			for _, path := range []string{runtimeUpdateStatePath(cfg), detentupdate.RecoveryStatePath(cfg.Global.Path)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("scheduler created local state %s: %v", path, err)
				}
			}
		})
	}
}

func TestRemoteRunnerCredentialChangeNotifiesBackendScope(t *testing.T) {
	root := t.TempDir()
	codexHome := filepath.Join(root, "codex-alpha")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatalf("create codex home: %v", err)
	}
	authPath := filepath.Join(codexHome, "auth.json")
	const initialSecret = "initial-secret-token"
	const refreshedSecret = "refreshed-secret-token"
	if err := os.WriteFile(authPath, []byte(initialSecret), 0o600); err != nil {
		t.Fatalf("write initial auth file: %v", err)
	}

	projectCfg := writeCodexRunnerProjectFixture(t, root, "alpha", "codex-alpha", "openai", codexHome)
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(hubServer.Close)

	logs := newCapturedSlogHandler()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	t.Setenv("DETENT_TEST_HUB_WORKER_TOKEN", "test-token")
	controller := NewShutdownController()
	cfg := BootConfig{
		Mode:     BootModeRunning,
		Headless: true,
		Version:  "dev",
		Shutdown: controller,
		Runner:   &workflowStartupRunner{started: make(chan struct{}, 1)},
		ConnectorFactory: func(workflowconfig.Config) (connector.Connector, error) {
			return fakehub.New(fakehub.Config{}), nil
		},
		remoteHeartbeatTicker: func(time.Duration) (<-chan time.Time, func()) {
			return make(chan time.Time), func() {}
		},
		remoteOrchestratorFactory: projectfixture.StubHostPressure(nil),
		Global: globalconfig.Config{
			Path:   filepath.Join(root, "runner.yaml"),
			Global: globalconfig.Settings{MaxConcurrentAgents: 1},
			Client: globalconfig.HubClient{
				URL:              hubServer.URL,
				TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN",
				OrganizationID:   "org_test",
				NativeProjects:   map[string]string{"alpha": "prj_alpha"},
			},
			Projects: []globalconfig.Project{projectCfg},
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- startRemoteRunner(ctx, cfg, newHubScheduling)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	testenv.WaitUntil(t, ctx, func() error {
		if controller.Active() {
			return nil
		}
		select {
		case err := <-done:
			return fmt.Errorf("remote runner exited before activation: %w", err)
		default:
			return errors.New("remote runner has not activated")
		}
	})

	replaceCredentialFile(t, authPath, refreshedSecret)

	testenv.WaitUntil(t, ctx, func() error {
		if logs.hasCredentialChange("alpha", "codex-alpha", "codex", "openai") {
			return nil
		}
		return errors.New("waiting for backend credential change notification")
	})

	logs.assertNoSecretLogged(t, initialSecret, refreshedSecret)

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("startRemoteRunner() = %v, want context.Canceled", err)
	}
	assertNoCodexProfileWatcherGoroutines(t)
}

func TestRemoteRunnerReconcileUpdatesCredentialWatchSet(t *testing.T) {
	root := t.TempDir()
	alphaHome := filepath.Join(root, "codex-alpha")
	bravoHome := filepath.Join(root, "codex-bravo")
	for _, dir := range []string{alphaHome, bravoHome} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create codex home %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte("initial"), 0o600); err != nil {
			t.Fatalf("write initial auth file in %s: %v", dir, err)
		}
	}

	alphaCfg := writeCodexRunnerProjectFixture(t, root, "alpha", "codex-alpha", "openai", alphaHome)
	bravoCfg := writeCodexRunnerProjectFixture(t, root, "bravo", "codex-bravo", "openai", bravoHome)

	logs := newCapturedSlogHandler()
	logger := slog.New(logs)
	events := hub.New[project.Event](hub.WithBuffer(16))

	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(hubServer.Close)
	t.Setenv("DETENT_TEST_HUB_WORKER_TOKEN", "test-token")

	initialGlobal := globalconfig.Config{
		Global: globalconfig.Settings{MaxConcurrentAgents: 2},
		Client: globalconfig.HubClient{
			URL:              hubServer.URL,
			TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN",
			OrganizationID:   "org_test",
			NativeProjects: map[string]string{
				"alpha": "prj_alpha",
				"bravo": "prj_bravo",
			},
		},
		Projects: []globalconfig.Project{alphaCfg},
	}
	ctx, cancel := context.WithCancel(t.Context())
	scheduling, err := newHubScheduling(ctx, initialGlobal, "dev", hubSchedulingOptions{logger: logger})
	if err != nil {
		t.Fatalf("newHubScheduling() error = %v", err)
	}
	manager, err := project.NewManager(project.ManagerConfigFromGlobal(initialGlobal), project.ManagerDependencies{
		Events: events,
		Logger: logger,
		ProjectDependencies: project.Dependencies{
			Scheduling: scheduling,
			Events:     events,
			Logger:     logger,
			Runner:     &workflowStartupRunner{started: make(chan struct{}, 2)},
			ConnectorFactory: func(workflowconfig.Config) (connector.Connector, error) {
				return fakehub.New(fakehub.Config{}), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	t.Cleanup(func() {
		cancel()
		manager.Wait()
		for _, runtimeProject := range manager.Registry().List() {
			_ = runtimeProject.Close()
		}
	})
	if err := manager.Start(ctx); err != nil {
		t.Fatalf("manager.Start() error = %v", err)
	}

	selected := remoterunner.NewConfigOwner(initialGlobal, func(globalconfig.Config) error { return nil })
	selected.Attach(manager, nil)

	watchDone := codexprofile.StartBackendCredentialWatchers(ctx, manager.Registry(), events, logger)
	t.Cleanup(func() {
		cancel()
		<-watchDone
	})

	if err := selected.ApplyProjects(ctx, globalconfig.Config{
		Client:   initialGlobal.Client,
		Projects: []globalconfig.Project{alphaCfg, bravoCfg},
	}); err != nil {
		t.Fatalf("ApplyProjects(add bravo) error = %v", err)
	}
	testenv.WaitUntil(t, ctx, func() error {
		if logs.lastWatchCount() == 2 {
			return nil
		}
		return fmt.Errorf("watch_count = %d, want 2", logs.lastWatchCount())
	})

	replaceCredentialFile(t, filepath.Join(bravoHome, "auth.json"), "bravo-relogin-1")
	testenv.WaitUntil(t, ctx, func() error {
		if logs.credentialChangeCount("bravo", "codex-bravo") == 1 {
			return nil
		}
		return errors.New("waiting for bravo credential change notification")
	})

	if err := selected.ApplyProjects(ctx, globalconfig.Config{
		Client:   initialGlobal.Client,
		Projects: []globalconfig.Project{bravoCfg},
	}); err != nil {
		t.Fatalf("ApplyProjects(remove alpha) error = %v", err)
	}
	testenv.WaitUntil(t, ctx, func() error {
		if logs.lastWatchCount() == 1 {
			return nil
		}
		return fmt.Errorf("watch_count = %d, want 1", logs.lastWatchCount())
	})

	replaceCredentialFile(t, filepath.Join(alphaHome, "auth.json"), "alpha-after-removal")
	replaceCredentialFile(t, filepath.Join(bravoHome, "auth.json"), "bravo-relogin-2")
	testenv.WaitUntil(t, ctx, func() error {
		if logs.credentialChangeCount("bravo", "codex-bravo") == 2 {
			return nil
		}
		return errors.New("waiting for second bravo credential change notification")
	})
	if got := logs.credentialChangeCount("alpha", "codex-alpha"); got != 0 {
		t.Fatalf("removed project alpha received %d credential change notifications, want 0", got)
	}

	cancel()
	<-watchDone
	assertNoCodexProfileWatcherGoroutines(t)
}

func writeCodexRunnerProjectFixture(t *testing.T, root, projectID, backendID, provider, codexHome string) globalconfig.Project {
	t.Helper()
	workdir := filepath.Join(root, "repo-"+projectID)
	if err := os.MkdirAll(filepath.Join(workdir, ".git"), 0o755); err != nil {
		t.Fatalf("create project git dir: %v", err)
	}
	workflowPath := filepath.Join(workdir, "WORKFLOW.md")
	workflow := fmt.Sprintf(`---
tracker:
  kind: hub_native
polling:
  interval_ms: 60000
agents:
  backends:
    - id: %s
      kind: codex
      provider: %s
      command: 'CODEX_HOME=%q codex app-server'
---
Work the issue.
`, backendID, provider, codexHome)
	if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	return globalconfig.Project{
		ID:       projectID,
		Workdir:  workdir,
		Workflow: workflowPath,
		Weight:   1,
		Priority: 3,
	}
}

func replaceCredentialFile(t *testing.T, path, content string) {
	t.Helper()
	replacement := path + ".replacement"
	if err := os.WriteFile(replacement, []byte(content), 0o600); err != nil {
		t.Fatalf("write replacement credential file: %v", err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatalf("replace credential file: %v", err)
	}
}

func assertNoCodexProfileWatcherGoroutines(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	stack := string(buf[:n])
	for _, fn := range []string{
		"codexprofile.startBackendCredentialWatchers",
		"codexprofile.startBackendCredentialFileWatcherWithRetry",
		"codexprofile.monitorBackendCredentialFile",
	} {
		if strings.Contains(stack, fn) {
			t.Fatalf("credential watcher goroutine %q still running after shutdown", fn)
		}
	}
}

type capturedLogRecord struct {
	message string
	attrs   map[string]string
}

type capturedSlogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func newCapturedSlogHandler() *capturedSlogHandler {
	return &capturedSlogHandler{}
}

func (h *capturedSlogHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *capturedSlogHandler) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]string)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{message: record.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *capturedSlogHandler) WithAttrs([]slog.Attr) slog.Handler {
	return h
}

func (h *capturedSlogHandler) WithGroup(string) slog.Handler {
	return h
}

func (h *capturedSlogHandler) hasCredentialChange(projectID, backendID, backendKind, provider string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.records {
		if rec.message != "backend credential file changed" {
			continue
		}
		if rec.attrs["project_id"] == projectID &&
			rec.attrs["backend_id"] == backendID &&
			rec.attrs["backend_kind"] == backendKind &&
			rec.attrs["provider"] == provider {
			return true
		}
	}
	return false
}

func (h *capturedSlogHandler) credentialChangeCount(projectID, backendID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, rec := range h.records {
		if rec.message == "backend credential file changed" &&
			rec.attrs["project_id"] == projectID &&
			rec.attrs["backend_id"] == backendID {
			count++
		}
	}
	return count
}

func (h *capturedSlogHandler) lastWatchCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := -1
	for _, rec := range h.records {
		if rec.message != "backend credential watch set updated" {
			continue
		}
		var count int
		if _, err := fmt.Sscanf(rec.attrs["watch_count"], "%d", &count); err == nil {
			last = count
		}
	}
	return last
}

func (h *capturedSlogHandler) assertNoSecretLogged(t *testing.T, secrets ...string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.records {
		for _, secret := range secrets {
			if strings.Contains(rec.message, secret) {
				t.Fatalf("credential content leaked in log message %q", rec.message)
			}
			for key, value := range rec.attrs {
				if strings.Contains(value, secret) {
					t.Fatalf("credential content leaked in log attribute %s", key)
				}
			}
		}
	}
}

func TestStartRemoteRunnerHostMetrics(t *testing.T) {
	for _, tt := range []struct {
		name     string
		roots    []string
		wantRoot string
	}{
		{name: "first configured project root", roots: []string{"", "workspaces", "other-workspaces"}, wantRoot: "workspaces"},
		{name: "no configured root", roots: []string{""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			global := globalconfig.Config{
				Global: globalconfig.Settings{MaxConcurrentAgents: 1},
				Client: globalconfig.HubClient{URL: "https://hub.example.test"},
			}
			for i, root := range tt.roots {
				id := fmt.Sprintf("project-%d", i)
				path := filepath.Join(dir, id+".md")
				workflow := fmt.Sprintf("---\ntracker:\n  kind: hub_native\nworkspace:\n  root: %q\n---\n\nTest workflow prompt.\n", root)
				if err := os.WriteFile(path, []byte(workflow), 0600); err != nil {
					t.Fatal(err)
				}
				global.Projects = append(global.Projects, globalconfig.Project{ID: id, Workdir: dir, Workflow: path, Weight: 1, Paused: true})
			}
			wantRoot := tt.wantRoot
			if wantRoot != "" {
				wantRoot = filepath.Join(dir, wantRoot)
			}
			synctest.Test(t, func(t *testing.T) {
				cfg := BootConfig{Global: global, Version: "dev", Isolated: &IsolatedRuntimeInfo{}, Runner: orchestrator.FakeRunner{}, Shutdown: NewShutdownController()}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				scheduling := &hostMetricsScheduling{
					Source:   &fakehubscheduling.Source{Connector: fakehub.New(fakehub.Config{})},
					roots:    make(chan string, 1),
					flushing: make(chan struct{}),
					flushed:  make(chan struct{}),
					release:  make(chan struct{}),
				}
				finishFlush := sync.OnceFunc(func() { close(scheduling.release) })
				defer finishFlush()
				runnerDone := make(chan error, 1)
				go func() {
					runnerDone <- startRemoteRunner(ctx, cfg, func(context.Context, globalconfig.Config, string, ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
						return scheduling, nil
					})
				}()
				synctest.Wait()
				select {
				case err := <-runnerDone:
					t.Fatalf("runner stopped before starting metrics: %v", err)
				default:
				}
				if got := scheduling.calls.Load(); got != 1 {
					t.Fatalf("RunHostMetrics calls = %d, want 1", got)
				}
				if got := <-scheduling.roots; got != wantRoot {
					t.Errorf("RunHostMetrics root = %q, want %q", got, wantRoot)
				}
				cancel()
				synctest.Wait()
				select {
				case err := <-runnerDone:
					t.Fatalf("runner returned before the metrics flush finished: %v", err)
				default:
				}
				select {
				case <-scheduling.flushing:
				default:
					t.Fatal("metrics worker did not receive cancellation")
				}
				finishFlush()
				synctest.Wait()
				select {
				case err := <-runnerDone:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("runner error = %v, want context cancellation", err)
					}
				default:
					t.Fatal("runner did not return after the metrics flush finished")
				}
				select {
				case <-scheduling.flushed:
				default:
					t.Fatal("metrics worker did not finish")
				}
				if got := scheduling.calls.Load(); got != 1 {
					t.Errorf("RunHostMetrics calls after shutdown = %d, want 1", got)
				}
			})
		})
	}
}

type hostMetricsScheduling struct {
	*fakehubscheduling.Source
	calls    atomic.Int32
	roots    chan string
	flushing chan struct{}
	flushed  chan struct{}
	release  chan struct{}
}

func (s *hostMetricsScheduling) RunHostMetrics(ctx context.Context, root string, _ time.Time) {
	if s.calls.Add(1) != 1 {
		return
	}
	s.roots <- root
	select {
	case <-ctx.Done():
	case <-s.release:
		return
	}
	close(s.flushing)
	<-s.release
	close(s.flushed)
}

type shutdownActiveScheduling struct {
	*fakehubscheduling.Source
	onSetUpdateOwner func()
}

func (s *shutdownActiveScheduling) SetUpdateOwner(func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation) {
	if s.onSetUpdateOwner != nil {
		s.onSetUpdateOwner()
	}
}

func TestStartRemoteRunnerAttachesUpdateOwnerAfterShutdownActivation(t *testing.T) {
	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "project.md")
	workflow := "---\ntracker:\n  kind: hub_native\n---\n\nPrompt.\n"
	if err := os.WriteFile(workflowPath, []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	global := globalconfig.Config{
		Global:   globalconfig.Settings{MaxConcurrentAgents: 1},
		Client:   globalconfig.HubClient{URL: "https://hub.example.test"},
		Projects: []globalconfig.Project{{ID: "project-1", Workdir: dir, Workflow: workflowPath, Weight: 1, Paused: true}},
	}
	shutdown := NewShutdownController()
	restart := NewRestartRequest()
	cfg := BootConfig{
		Global:   global,
		Version:  "dev",
		Isolated: &IsolatedRuntimeInfo{},
		Runner:   orchestrator.FakeRunner{},
		Shutdown: shutdown,
		Restart:  restart,
	}
	var activeWhenAttached atomic.Bool
	var restartAccepted atomic.Bool
	attached := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	scheduling := &shutdownActiveScheduling{
		Source: &fakehubscheduling.Source{Connector: fakehub.New(fakehub.Config{})},
		onSetUpdateOwner: func() {
			activeWhenAttached.Store(shutdown.Active())
			restartAccepted.Store(requestUpdateRestart(shutdown, restart, "/usr/local/bin/detent"))
			select {
			case attached <- struct{}{}:
			default:
			}
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- startRemoteRunner(ctx, cfg, func(context.Context, globalconfig.Config, string, ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
			return scheduling, nil
		})
	}()

	select {
	case <-attached:
	case <-ctx.Done():
		t.Fatal("timed out waiting for SetUpdateOwner")
	}
	if !activeWhenAttached.Load() {
		t.Fatal("SetUpdateOwner was called while shutdown controller was inactive")
	}
	if !restartAccepted.Load() {
		t.Fatal("requestUpdateRestart was declined when update owner attached")
	}
	if err := <-done; err != nil {
		t.Fatalf("startRemoteRunner() error = %v, want nil on update restart drain", err)
	}
	if restart.Binary() != "/usr/local/bin/detent" {
		t.Fatalf("restart.Binary() = %q, want %q", restart.Binary(), "/usr/local/bin/detent")
	}
}

type offlineFailingReleaseClient struct {
	listCalls atomic.Int32
	err       error
}

func (c *offlineFailingReleaseClient) ListReleases(context.Context) ([]detentupdate.Release, error) {
	c.listCalls.Add(1)
	return nil, c.err
}

func (c *offlineFailingReleaseClient) GetRelease(context.Context, string) (detentupdate.Release, error) {
	return detentupdate.Release{}, c.err
}

func (c *offlineFailingReleaseClient) Download(context.Context, string) ([]byte, error) {
	return nil, c.err
}

type enrolledUpdateScheduling struct {
	*fakehubscheduling.Source
	onSetUpdateOwner func(func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation, bool)
}

func (s *enrolledUpdateScheduling) SetUpdateOwner(owner func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation, runtimeHeartbeatOnly bool) {
	if s.onSetUpdateOwner != nil {
		s.onSetUpdateOwner(owner, runtimeHeartbeatOnly)
	}
}

func TestStartRemoteRunnerReclaimsAbandonedStagingOfflineAcrossPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git remote runner staging reclaim integration test in -short mode")
	}
	for _, tc := range []struct {
		name       string
		supervised bool
		enrolled   bool
	}{
		{name: "unsupervised", supervised: false, enrolled: false},
		{name: "supervised_different_pid", supervised: true, enrolled: false},
		{name: "enrolled_with_lifecycle", supervised: false, enrolled: true},
		{name: "enrolled_supervised_different_pid", supervised: true, enrolled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			workflowPath := filepath.Join(dir, "project.md")
			workflow := "---\ntracker:\n  kind: hub_native\n---\n\nPrompt.\n"
			if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
				t.Fatal(err)
			}
			globalPath := filepath.Join(dir, "global.yaml")
			global := globalconfig.Config{
				Path:     globalPath,
				Global:   globalconfig.Settings{MaxConcurrentAgents: 1},
				Client:   globalconfig.HubClient{URL: "https://hub.example.test"},
				Projects: []globalconfig.Project{{ID: "project-1", Workdir: dir, Workflow: workflowPath, Weight: 1, Paused: true}},
			}
			offlineClient := &offlineFailingReleaseClient{err: errors.New("release source offline")}
			tickWaiting := make(chan struct{}, 1)
			tickRelease := make(chan struct{})
			cfg := BootConfig{
				Global:        global,
				RuntimeDBPath: ":memory:",
				Version:       "1.0.0",
				Runner:        orchestrator.FakeRunner{},
				Shutdown:      NewShutdownController(),
				releaseClient: offlineClient,
				updateWait: func(ctx context.Context, _ time.Duration) bool {
					select {
					case tickWaiting <- struct{}{}:
					case <-ctx.Done():
						return false
					}
					select {
					case <-tickRelease:
						return true
					case <-ctx.Done():
						return false
					}
				},
			}
			if tc.supervised {
				cfg.Restart = &RestartRequest{control: &controllerConnection{}}
			}
			if tc.enrolled {
				cfg.lifecycle = remoterunner.NewLifecycle("1.0.0", "rev-1", func(context.Context, runnerauth.LifecycleCommand) error {
					return nil
				})
			}

			workersDir := filepath.Join(filepath.Dir(runtimeUpdateStatePath(cfg)), "workers")
			if err := os.MkdirAll(workersDir, 0o700); err != nil {
				t.Fatal(err)
			}
			resolvedWorkersDir, err := filepath.EvalSymlinks(workersDir)
			if err != nil {
				t.Fatal(err)
			}
			installDigest := sha256.Sum256([]byte(filepath.Clean(resolvedWorkersDir)))
			installID := hex.EncodeToString(installDigest[:8])

			stageDir := workersDir
			if tc.supervised {
				stageDir = filepath.Join(workersDir, fmt.Sprintf("controller-%d", os.Getpid()+100000))
				if err := os.MkdirAll(stageDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			const preservedCount = 40
			preservedPaths := make([]string, 0, preservedCount+1)
			for i := range preservedCount {
				p := filepath.Join(stageDir, fmt.Sprintf("sibling-%02d.dat", i))
				if err := os.WriteFile(p, []byte("keep-sibling"), 0o600); err != nil {
					t.Fatal(err)
				}
				preservedPaths = append(preservedPaths, p)
			}
			if tc.supervised {
				publishedWorker := filepath.Join(stageDir, "worker-"+strings.Repeat("a", 64), "detent")
				if err := os.MkdirAll(filepath.Dir(publishedWorker), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(publishedWorker, []byte("published-worker"), 0o700); err != nil {
					t.Fatal(err)
				}
				preservedPaths = append(preservedPaths, publishedWorker)
			}

			const abandonedCount = 10
			abandonedDirs := make([]string, 0, abandonedCount)
			abandonedLocks := make([]string, 0, abandonedCount)
			staleLockBody := []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n")
			for i := range abandonedCount {
				genID := fmt.Sprintf("000000000000%04x", i+1)
				abandonedDir := filepath.Join(stageDir, fmt.Sprintf(".install-%s-%s-abandoned", installID, genID))
				if err := os.MkdirAll(abandonedDir, 0o700); err != nil {
					t.Fatal(err)
				}
				bindingBody := fmt.Sprintf("installation_id=%s\ngeneration_id=%s\nstage_name=%s\n", installID, genID, filepath.Base(abandonedDir))
				if err := os.WriteFile(filepath.Join(abandonedDir, ".detent-stage-owner"), []byte(bindingBody), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(abandonedDir, "detent"), []byte("abandoned-worker-binary"), 0o700); err != nil {
					t.Fatal(err)
				}
				lockPath := filepath.Join(stageDir, fmt.Sprintf(".stage-%s-%s.lock", installID, genID))
				if err := os.WriteFile(lockPath, staleLockBody, 0o600); err != nil {
					t.Fatal(err)
				}
				abandonedDirs = append(abandonedDirs, abandonedDir)
				abandonedLocks = append(abandonedLocks, lockPath)
			}

			type attachedOwner struct {
				handle               func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation
				runtimeHeartbeatOnly bool
			}
			ownerCh := make(chan attachedOwner, 1)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- startRemoteRunner(ctx, cfg, func(context.Context, globalconfig.Config, string, ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
					return &enrolledUpdateScheduling{
						Source: &fakehubscheduling.Source{Connector: fakehub.New(fakehub.Config{})},
						onSetUpdateOwner: func(owner func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation, runtimeHeartbeatOnly bool) {
							select {
							case ownerCh <- attachedOwner{handle: owner, runtimeHeartbeatOnly: runtimeHeartbeatOnly}:
							default:
							}
						},
					}, nil
				})
			}()

			var updateOwner attachedOwner
			if tc.enrolled {
				select {
				case updateOwner = <-ownerCh:
				case err := <-done:
					t.Fatalf("startRemoteRunner exited on offline PrepareWorkers failure: %v", err)
				case <-ctx.Done():
					t.Fatal("timed out waiting for SetUpdateOwner after offline PrepareWorkers")
				}
				if !updateOwner.runtimeHeartbeatOnly {
					t.Fatal("SetUpdateOwner runtimeHeartbeatOnly = false, want true when lifecycle reporter is set")
				}
			} else {
				select {
				case <-tickWaiting:
				case err := <-done:
					t.Fatalf("startRemoteRunner exited on offline PrepareWorkers failure: %v", err)
				case <-ctx.Done():
					t.Fatal("timed out waiting for scheduler loop after offline PrepareWorkers")
				}
			}

			if tc.supervised {
				wantCurrentRoot := filepath.Join(workersDir, fmt.Sprintf("controller-%d", os.Getpid()))
				if cfg.Restart.artifactRoot != wantCurrentRoot || cfg.Restart.artifactRoot == stageDir {
					t.Fatalf("supervised artifactRoot = %q, want distinct current PID root %q (prior=%q)", cfg.Restart.artifactRoot, wantCurrentRoot, stageDir)
				}
			}

			remainingAfterFirstPass := 0
			for _, abandonedDir := range abandonedDirs {
				if _, err := os.Stat(abandonedDir); err == nil {
					remainingAfterFirstPass++
				}
			}
			if remainingAfterFirstPass == 0 {
				t.Fatal("expected abandoned staging beyond the first bounded pass to remain after startup")
			}

			reclaimedAll := func() bool {
				for _, p := range append(append([]string(nil), abandonedDirs...), abandonedLocks...) {
					if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
						return false
					}
				}
				return true
			}

			if tc.enrolled {
				waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
				defer waitCancel()
				testenv.WaitUntil(t, waitCtx, func() error {
					select {
					case err := <-done:
						t.Fatalf("startRemoteRunner exited unexpectedly during enrolled offline maintenance: %v", err)
					default:
					}
					if reclaimedAll() {
						return nil
					}
					updateOwner.handle(ctx, nil)
					return errors.New("abandoned staging still present")
				})
				select {
				case <-tickWaiting:
					t.Fatal("Scheduler.Run unexpectedly waited for a timer tick when lifecycle reporter is set")
				default:
				}
			} else {
				for range 20 {
					if reclaimedAll() {
						break
					}
					select {
					case tickRelease <- struct{}{}:
					case err := <-done:
						t.Fatalf("startRemoteRunner exited unexpectedly during offline retention: %v", err)
					}
					select {
					case <-tickWaiting:
					case err := <-done:
						t.Fatalf("startRemoteRunner exited unexpectedly after offline retention tick: %v", err)
					}
				}
				if calls := offlineClient.listCalls.Load(); calls < 2 {
					t.Fatalf("offline release client listCalls = %d, want >= 2", calls)
				}
			}

			if !reclaimedAll() {
				t.Fatal("offline startup scheduler did not reclaim all abandoned stages and locks across bounded passes")
			}
			for _, p := range preservedPaths {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("preserved sibling %s was removed: %v", p, err)
				}
			}

			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("startRemoteRunner() = %v, want context.Canceled", err)
			}
		})
	}
}
