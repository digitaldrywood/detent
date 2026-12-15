package remoterunner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	configwatcher "github.com/digitaldrywood/detent/internal/config/watcher"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hostpressure"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type recordingManager struct {
	configs []project.ManagerConfig
	err     error
}

func (m *recordingManager) Reconcile(_ context.Context, cfg project.ManagerConfig) (project.ReconcileResult, error) {
	m.configs = append(m.configs, cfg)
	return project.ReconcileResult{}, m.err
}

func runnerTestConfig(capacity int, logLevel string, projectID, nativeID string) globalconfig.Config {
	return globalconfig.Config{
		Path:     "global.yaml",
		LogLevel: logLevel,
		Global:   globalconfig.Settings{MaxConcurrentAgents: capacity},
		Projects: []globalconfig.Project{{ID: projectID, Weight: 1, Pool: "default"}},
		Client:   globalconfig.HubClient{Capacity: capacity, NativeProjects: map[string]string{projectID: nativeID}},
	}
}

func TestConfigOwnerMergesHubRoutingWithFileSettings(t *testing.T) {
	t.Parallel()

	reconcileErr := errors.New("reconcile failed")
	runtimeErr := errors.New("reconfigure failed")
	initial := runnerTestConfig(2, "info", "routed", "prj_example")
	fileReload := runnerTestConfig(4, "debug", "file-only", "prj_file")
	wantFileReload := fileReload
	wantFileReload.Projects, wantFileReload.Client.NativeProjects = initial.Projects, initial.Client.NativeProjects
	hubRouting := runnerTestConfig(9, "error", "moved", "prj_moved")
	wantHubRouting := initial
	wantHubRouting.Projects = []globalconfig.Project{{ID: "moved", Weight: 1, Pool: "default"}}
	wantHubRouting.Client.NativeProjects = map[string]string{"moved": "prj_moved"}

	tests := []struct {
		name         string
		detached     bool
		runtimeErr   error
		reconcileErr error
		apply        func(context.Context, *ConfigOwner) error
		wantErr      error
		wantErrText  string
		wantCurrent  globalconfig.Config
		wantRuntime  []globalconfig.Config
		wantManager  []globalconfig.Config
		wantSynced   [][]globalconfig.Project
	}{
		{
			name: "file reload applies capacity and keeps Hub routing",
			apply: func(ctx context.Context, owner *ConfigOwner) error {
				_, err := owner.ApplyFile(ctx, fileReload)
				return err
			},
			wantCurrent: wantFileReload,
			wantRuntime: []globalconfig.Config{wantFileReload},
			wantManager: []globalconfig.Config{wantFileReload},
			wantSynced:  [][]globalconfig.Project{initial.Projects},
		},
		{
			name: "Hub routing keeps reloaded file settings and owns its copy",
			apply: func(ctx context.Context, owner *ConfigOwner) error {
				routed := hubRouting
				routed.Projects = []globalconfig.Project{{ID: "moved", Weight: 1, Pool: "default"}}
				routed.Client.NativeProjects = map[string]string{"moved": "prj_moved"}
				err := owner.ApplyProjects(ctx, routed)
				routed.Projects[0].Pool = "mutated"
				routed.Client.NativeProjects["moved"] = "mutated"
				return err
			},
			wantCurrent: wantHubRouting,
			wantRuntime: []globalconfig.Config{wantHubRouting},
			wantManager: []globalconfig.Config{wantHubRouting},
			wantSynced:  [][]globalconfig.Project{wantHubRouting.Projects},
		},
		{
			name:         "reconcile failure restores previous runtime",
			reconcileErr: reconcileErr,
			apply: func(ctx context.Context, owner *ConfigOwner) error {
				_, err := owner.ApplyFile(ctx, fileReload)
				return err
			},
			wantErr:     reconcileErr,
			wantCurrent: initial,
			wantRuntime: []globalconfig.Config{wantFileReload, initial},
			wantManager: []globalconfig.Config{wantFileReload},
		},
		{
			name:       "runtime failure skips reconcile",
			runtimeErr: runtimeErr,
			apply: func(ctx context.Context, owner *ConfigOwner) error {
				return owner.ApplyProjects(ctx, hubRouting)
			},
			wantErr:     runtimeErr,
			wantCurrent: initial,
			wantRuntime: []globalconfig.Config{wantHubRouting},
		},
		{
			name:     "owner without a project manager refuses",
			detached: true,
			apply: func(ctx context.Context, owner *ConfigOwner) error {
				_, err := owner.ApplyFile(ctx, fileReload)
				return err
			},
			wantErrText: "runner project manager is unavailable",
			wantCurrent: initial,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var runtime []globalconfig.Config
			var synced [][]globalconfig.Project
			manager := &recordingManager{err: tt.reconcileErr}
			owner := NewConfigOwner(initial, func(cfg globalconfig.Config) error {
				runtime = append(runtime, cfg)
				if len(runtime) == 1 {
					return tt.runtimeErr
				}
				return nil
			})
			if !tt.detached {
				owner.Attach(manager, func(projects []globalconfig.Project) { synced = append(synced, projects) })
			}

			err := tt.apply(t.Context(), owner)
			switch {
			case tt.wantErrText != "":
				if err == nil || err.Error() != tt.wantErrText {
					t.Fatalf("apply error = %v, want %q", err, tt.wantErrText)
				}
			case !errors.Is(err, tt.wantErr):
				t.Fatalf("apply error = %v, want %v", err, tt.wantErr)
			}
			if got := owner.Current(); !reflect.DeepEqual(got, tt.wantCurrent) {
				t.Fatalf("current = %#v, want %#v", got, tt.wantCurrent)
			}
			if !reflect.DeepEqual(runtime, tt.wantRuntime) {
				t.Fatalf("runtime applications = %#v, want %#v", runtime, tt.wantRuntime)
			}
			var wantManager []project.ManagerConfig
			for _, cfg := range tt.wantManager {
				wantManager = append(wantManager, project.ManagerConfigFromGlobal(cfg))
			}
			if !reflect.DeepEqual(manager.configs, wantManager) {
				t.Fatalf("reconciled = %#v, want %#v", manager.configs, wantManager)
			}
			if !reflect.DeepEqual(synced, tt.wantSynced) {
				t.Fatalf("dispatch syncs = %#v, want %#v", synced, tt.wantSynced)
			}
		})
	}
}

type noopWorkflowWatcher struct{}

func (noopWorkflowWatcher) Watch(ctx context.Context) (<-chan configwatcher.Update, error) {
	ch := make(chan configwatcher.Update)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

type noopRunner struct{}

func (noopRunner) Run(context.Context, orchestrator.RunRequest) (orchestrator.RunResult, error) {
	return orchestrator.RunResult{}, nil
}

type noopScheduling struct{}

func (noopScheduling) HeartbeatInterval() time.Duration { return time.Minute }

func (noopScheduling) FetchCandidateIssues(context.Context, orchestrator.SchedulingRequest) ([]connector.Issue, error) {
	return nil, nil
}

func (noopScheduling) AdoptClaim(context.Context, connector.Issue, time.Time) (orchestrator.Claimed, error) {
	return orchestrator.Claimed{}, nil
}

func (noopScheduling) RenewClaim(context.Context, string, time.Time) (orchestrator.Claimed, error) {
	return orchestrator.Claimed{}, nil
}

func (noopScheduling) ReleaseClaim(context.Context, string, string) error { return nil }

func (noopScheduling) ConnectorForProject(string) (connector.Connector, bool) {
	return fakehub.New(fakehub.Config{}), true
}

type claimRecordingCheckClient struct {
	projectID string
	claimed   chan string
	once      sync.Once
	claims    atomic.Int64
}

func (c *claimRecordingCheckClient) SubmitRemoteCheckJob(context.Context, tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, nil
}

func (c *claimRecordingCheckClient) GetRemoteCheckJob(context.Context, string) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, nil
}

func (c *claimRecordingCheckClient) ClaimNextRemoteCheckJob(ctx context.Context, _ tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	c.claims.Add(1)
	c.once.Do(func() {
		c.claimed <- c.projectID
	})
	return tracker.RemoteCheckJob{}, false, ctx.Err()
}

func (c *claimRecordingCheckClient) RenewRemoteCheckJobLease(context.Context, string, tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	return tracker.RemoteCheckJobRenewResponse{}, nil
}

func (c *claimRecordingCheckClient) CompleteRemoteCheckJob(context.Context, string, tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, nil
}

func (c *claimRecordingCheckClient) CancelRemoteCheckJob(context.Context, string) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, nil
}

func TestConfigOwnerMultiProjectCheckWorkerReloadRace(t *testing.T) {
	t.Parallel()

	newFixture := func(t *testing.T) (
		context.Context,
		*ConfigOwner,
		*project.Manager,
		map[string]*claimRecordingCheckClient,
		map[string]*atomic.Int64,
		runnerauth.ProjectConfiguration,
		runnerauth.ProjectConfiguration,
		globalconfig.Config,
	) {
		t.Helper()
		root := t.TempDir()
		workflowPath := filepath.Join(root, "WORKFLOW.md")
		workflowContent := "---\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\n---\nWork.\n"
		if err := os.WriteFile(workflowPath, []byte(workflowContent), 0o600); err != nil {
			t.Fatal(err)
		}
		workflow, err := workflowconfig.LoadWorkflow(workflowPath)
		if err != nil {
			t.Fatal(err)
		}
		descriptor, err := workflowconfig.ResolvePolicy(workflow)
		if err != nil {
			t.Fatal(err)
		}
		workflow.Config.Policy = descriptor

		alpha := globalconfig.Project{ID: "prj_alpha", Workflow: workflowPath, Workdir: root, Weight: 1, Paused: true}
		beta := globalconfig.Project{ID: "prj_beta", Workflow: workflowPath, Workdir: root, Weight: 1, Paused: true}
		initial := globalconfig.Config{
			Path:     filepath.Join(root, "global.yaml"),
			LogLevel: "info",
			Global:   globalconfig.Settings{MaxConcurrentAgents: 2},
			Projects: []globalconfig.Project{alpha, beta},
			Client: globalconfig.HubClient{
				Capacity: 2,
				NativeProjects: map[string]string{
					"prj_alpha": "prj_alpha",
					"prj_beta":  "prj_beta",
				},
			},
		}
		reloadedFile := initial
		reloadedFile.LogLevel = "debug"
		reloadedFile.Projects = nil
		reloadedFile.Client.NativeProjects = nil

		clients := map[string]*claimRecordingCheckClient{
			"prj_alpha": {projectID: "prj_alpha", claimed: make(chan string, 1)},
			"prj_beta":  {projectID: "prj_beta", claimed: make(chan string, 1)},
		}
		loopStops := map[string]*atomic.Int64{
			"prj_alpha": {},
			"prj_beta":  {},
		}

		ctx, cancel := context.WithCancel(t.Context())
		manager, err := project.NewManager(project.ManagerConfigFromGlobal(initial), project.ManagerDependencies{
			Logger: slog.New(slog.DiscardHandler),
			ProjectFactory: func(cfg globalconfig.Project) (*project.Project, error) {
				client := clients[cfg.ID]
				stops := loopStops[cfg.ID]
				worker := &remotecheck.Worker{
					Client:          client,
					RunnerID:        "runner-example",
					Capabilities:    []string{"gate", "sprite"},
					AllowedCommands: []string{"go test ./..."},
				}
				return project.NewContext(ctx, project.Config{Project: cfg, Workflow: workflow}, project.Dependencies{
					Runner:     noopRunner{},
					Scheduling: noopScheduling{},
					Logger:     slog.New(slog.DiscardHandler),
					ConnectorFactory: func(workflowconfig.Config) (connector.Connector, error) {
						return fakehub.New(fakehub.Config{}), nil
					},
					WorkflowWatcherFactory: func(string) (project.WorkflowWatcher, error) {
						return noopWorkflowWatcher{}, nil
					},
					OrchestratorFactory: func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
						sample := func(context.Context) (hostpressure.Sample, error) { return hostpressure.Sample{}, nil }
						deps.ReadMemoryPressure = sample
						deps.ReadIOPressure = sample
						deps.ReadCPUPressure = sample
						return orchestrator.New(cfg, deps)
					},
					CheckWorkerLoop: func(loopCtx context.Context) error {
						err := worker.RunLoop(loopCtx, time.Hour)
						stops.Add(1)
						return err
					},
				})
			},
		})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			manager.Wait()
			for _, p := range manager.Registry().List() {
				if err := p.Close(); err != nil {
					t.Error(err)
				}
			}
		})
		owner := NewConfigOwner(initial, func(globalconfig.Config) error { return nil })
		owner.Attach(manager, nil)
		if err := manager.Start(ctx); err != nil {
			t.Fatal(err)
		}

		desiredAlpha := runnerauth.ProjectConfiguration{
			ProjectID:       "prj_alpha",
			Authority:       "hub_configuration",
			ConfigRevision:  strings.Repeat("a", 64),
			Registered:      true,
			Paused:          false,
			Source:          "cloud_workflow",
			EffectivePolicy: &descriptor,
			SelectedPolicy:  &descriptor,
			ObservedAt:      time.Now().UTC(),
		}
		desiredBeta := desiredAlpha
		desiredBeta.ProjectID = "prj_beta"
		desiredBeta.ConfigRevision = strings.Repeat("b", 64)

		return ctx, owner, manager, clients, loopStops, desiredAlpha, desiredBeta, reloadedFile
	}

	t.Run("project unpaused before global config reload keeps polling check-jobs/claim", func(t *testing.T) {
		t.Parallel()
		ctx, owner, manager, clients, loopStops, desiredAlpha, desiredBeta, reloadedFile := newFixture(t)

		viewBeta := owner.ApplyHubConfiguration(ctx, "prj_beta", desiredBeta)
		if !viewBeta.Applied || viewBeta.Paused || !viewBeta.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(prj_beta) = %+v, want applied running project", viewBeta)
		}
		select {
		case <-clients["prj_beta"].claimed:
		case <-ctx.Done():
			t.Fatal("prj_beta never polled check-jobs/claim before reload")
		}

		if _, err := owner.ApplyFile(ctx, reloadedFile); err != nil {
			t.Fatalf("ApplyFile() error = %v", err)
		}

		viewAlpha := owner.ApplyHubConfiguration(ctx, "prj_alpha", desiredAlpha)
		if !viewAlpha.Applied || viewAlpha.Paused || !viewAlpha.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(prj_alpha) = %+v, want applied running project", viewAlpha)
		}
		select {
		case <-clients["prj_alpha"].claimed:
		case <-ctx.Done():
			t.Fatal("prj_alpha never polled check-jobs/claim")
		}

		for _, id := range []string{"prj_alpha", "prj_beta"} {
			p, ok := manager.Registry().Get(project.ID(id))
			if !ok || p.Paused() || !p.Running() {
				t.Fatalf("project %s state: ok=%v paused=%v running=%v, want registered unpaused running", id, ok, ok && p.Paused(), ok && p.Running())
			}
			if got := clients[id].claims.Load(); got == 0 {
				t.Fatalf("project %s check-jobs/claim polls = %d, want > 0", id, got)
			}
		}
		if stops := loopStops["prj_beta"].Load(); stops != 0 {
			t.Fatalf("prj_beta check-worker loop was stopped %d times by global config reload, want 0", stops)
		}
		for _, cfg := range owner.Current().Projects {
			if cfg.Paused {
				t.Fatalf("ConfigOwner.Current() left project %s paused after ApplyHubConfiguration", cfg.ID)
			}
		}
	})

	t.Run("concurrent hub configuration and global config reload keep both check-workers running", func(t *testing.T) {
		t.Parallel()
		ctx, owner, manager, clients, _, desiredAlpha, desiredBeta, reloadedFile := newFixture(t)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var applyErr error
		var viewBeta runnerauth.ProjectConfiguration
		wg.Go(func() {
			<-start
			viewBeta = owner.ApplyHubConfiguration(ctx, "prj_beta", desiredBeta)
		})
		wg.Go(func() {
			<-start
			_, applyErr = owner.ApplyFile(ctx, reloadedFile)
		})
		close(start)
		wg.Wait()

		if applyErr != nil {
			t.Fatalf("ApplyFile() error = %v", applyErr)
		}
		if !viewBeta.Applied || viewBeta.Paused || !viewBeta.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(prj_beta) = %+v, want applied running project", viewBeta)
		}
		viewAlpha := owner.ApplyHubConfiguration(ctx, "prj_alpha", desiredAlpha)
		if !viewAlpha.Applied || viewAlpha.Paused || !viewAlpha.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(prj_alpha) = %+v, want applied running project", viewAlpha)
		}

		for _, id := range []string{"prj_alpha", "prj_beta"} {
			select {
			case <-clients[id].claimed:
			case <-ctx.Done():
				t.Fatalf("project %s never polled check-jobs/claim", id)
			}
			p, ok := manager.Registry().Get(project.ID(id))
			if !ok || p.Paused() || !p.Running() {
				t.Fatalf("project %s state: ok=%v paused=%v running=%v, want registered unpaused running", id, ok, ok && p.Paused(), ok && p.Running())
			}
		}
	})

	t.Run("detached project is not resurrected by subsequent global config reload", func(t *testing.T) {
		t.Parallel()
		ctx, owner, manager, clients, _, desiredAlpha, desiredBeta, reloadedFile := newFixture(t)

		detachBeta := desiredBeta
		detachBeta.Registered = false
		detachBeta.Paused = true
		viewBeta := owner.ApplyHubConfiguration(ctx, "prj_beta", detachBeta)
		if !viewBeta.Applied || viewBeta.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(detach prj_beta) = %+v, want applied detached", viewBeta)
		}
		viewAlpha := owner.ApplyHubConfiguration(ctx, "prj_alpha", desiredAlpha)
		if !viewAlpha.Applied || viewAlpha.Paused || !viewAlpha.RuntimeRegistered {
			t.Fatalf("ApplyHubConfiguration(prj_alpha) = %+v, want applied running project", viewAlpha)
		}

		if _, err := owner.ApplyFile(ctx, reloadedFile); err != nil {
			t.Fatalf("ApplyFile() error = %v", err)
		}

		if _, ok := manager.Registry().Get("prj_beta"); ok {
			t.Fatal("detached prj_beta was resurrected by global config reload")
		}
		select {
		case <-clients["prj_alpha"].claimed:
		case <-ctx.Done():
			t.Fatal("prj_alpha never polled check-jobs/claim")
		}
		p, ok := manager.Registry().Get("prj_alpha")
		if !ok || p.Paused() || !p.Running() {
			t.Fatalf("prj_alpha state: ok=%v paused=%v running=%v, want registered unpaused running", ok, ok && p.Paused(), ok && p.Running())
		}
	})
}

func TestConfigOwnerApplyProjectsManagedWorkspaceAndIsolation(t *testing.T) {
	t.Parallel()

	workspaceRoot := t.TempDir()
	healthyWorkdir := filepath.Join(workspaceRoot, "prj_healthy")
	foreignWorkdir := filepath.Join(workspaceRoot, "prj_foreign")
	brokenWorkdir := filepath.Join(workspaceRoot, "prj_broken")
	for _, dir := range []string{healthyWorkdir, foreignWorkdir, brokenWorkdir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	initial := globalconfig.Config{
		WorkspaceRoot: workspaceRoot,
		Client: globalconfig.HubClient{
			URL:            "https://hub.example.test",
			OrganizationID: "org_example",
			IdentityFile:   filepath.Join(t.TempDir(), "identity.json"),
		},
	}

	newWorkflow := func(root, sourceRoot string) workflowconfig.Workflow {
		cfg := workflowconfig.Default()
		cfg.Tracker.Kind = workflowconfig.TrackerHubNative
		cfg.Tracker.Repository = "example-org/example-project"
		cfg.Workspace.Root = root
		cfg.Workspace.SourceRoot = sourceRoot
		return workflowconfig.Workflow{Config: cfg, Prompt: "Work the issue."}
	}

	ctx, cancel := context.WithCancel(t.Context())
	manager, err := project.NewManager(project.ManagerConfigFromGlobal(initial), project.ManagerDependencies{
		Logger: slog.New(slog.DiscardHandler),
		ProjectFactory: func(cfg globalconfig.Project) (*project.Project, error) {
			if cfg.ID == "prj_broken" {
				return nil, fmt.Errorf("%w: create workspace backend: %w", project.ErrProjectDefinition, &os.PathError{
					Op:   "mkdir",
					Path: "/Users/other-user",
					Err:  syscall.EACCES,
				})
			}
			wf := newWorkflow(".detent/workspaces", ".")
			if cfg.ID == "prj_foreign" {
				wf = newWorkflow("/Users/other-user/code/workspaces", "/Users/other-user/code/repo")
			}
			return project.NewContext(ctx, project.Config{Project: cfg, Workflow: wf}, project.Dependencies{
				Runner:     noopRunner{},
				Scheduling: noopScheduling{},
				Logger:     slog.New(slog.DiscardHandler),
				ConnectorFactory: func(workflowconfig.Config) (connector.Connector, error) {
					return fakehub.New(fakehub.Config{}), nil
				},
				WorkflowWatcherFactory: func(string) (project.WorkflowWatcher, error) {
					return noopWorkflowWatcher{}, nil
				},
				OrchestratorFactory: func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
					sample := func(context.Context) (hostpressure.Sample, error) { return hostpressure.Sample{}, nil }
					deps.ReadMemoryPressure = sample
					deps.ReadIOPressure = sample
					deps.ReadCPUPressure = sample
					return orchestrator.New(cfg, deps)
				},
			})
		},
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		manager.Wait()
		for _, p := range manager.Registry().List() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		}
	})

	owner := NewConfigOwner(initial, func(globalconfig.Config) error { return nil })
	owner.Attach(manager, nil)
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}

	routed := initial
	routed.Client.NativeProjects = map[string]string{
		"prj_healthy": "prj_healthy",
		"prj_foreign": "prj_foreign",
		"prj_broken":  "prj_broken",
	}
	routed.Projects = []globalconfig.Project{
		{ID: "prj_healthy", Workflow: filepath.Join(healthyWorkdir, "WORKFLOW.md"), Workdir: healthyWorkdir, Weight: 1},
		{ID: "prj_foreign", Workflow: filepath.Join(foreignWorkdir, "WORKFLOW.md"), Workdir: foreignWorkdir, Weight: 1},
		{ID: "prj_broken", Workflow: filepath.Join(brokenWorkdir, "WORKFLOW.md"), Workdir: brokenWorkdir, Weight: 1},
	}

	if err := owner.ApplyProjects(ctx, routed); err != nil {
		t.Fatalf("ApplyProjects() error = %v, want isolated project failure without rollback", err)
	}

	healthy, ok := manager.Registry().Get("prj_healthy")
	if !ok || !healthy.Running() {
		t.Fatalf("prj_healthy state: ok=%v running=%v, want running sibling project", ok, ok && healthy.Running())
	}

	foreign, ok := manager.Registry().Get("prj_foreign")
	if !ok || !foreign.Running() {
		t.Fatalf("prj_foreign state: ok=%v running=%v, want reconciled project using managed root", ok, ok && foreign.Running())
	}
	wantForeignRoot := filepath.Join(foreignWorkdir, ".detent", "workspaces")
	if got := foreign.Workflow().Config.Workspace; got.Root != wantForeignRoot || got.SourceRoot != foreignWorkdir {
		t.Fatalf("prj_foreign workspace = (%q, %q), want (%q, %q)", got.Root, got.SourceRoot, wantForeignRoot, foreignWorkdir)
	}

	if _, ok := manager.Registry().Get("prj_broken"); ok {
		t.Fatal("prj_broken unexpectedly registered as active project")
	}
	pending, ok := manager.Registry().Pending("prj_broken")
	if !ok {
		t.Fatal("prj_broken missing from pending projects")
	}
	if !pending.RetryStopped || !strings.Contains(pending.LastError, "permission denied") {
		t.Fatalf("prj_broken pending health = %+v, want terminal permission error", pending)
	}
}
