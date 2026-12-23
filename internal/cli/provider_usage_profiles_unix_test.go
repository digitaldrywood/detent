//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/cli/providerprobe"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestAntigravityPollKeepsCommandProfilesSeparate(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	usage := &runner.ProviderUsage{}
	for _, profile := range []struct {
		label     string
		remaining float64
		used      float64
		reset     time.Time
	}{
		{"a@example.com", 0.75, 25, now.Add(time.Hour)},
		{"b@example.com", 0, 100, now.Add(2 * time.Hour)},
	} {
		t.Run(profile.label, func(t *testing.T) {
			dir := t.TempDir()
			command := filepath.Join(dir, "agy")
			marker := filepath.Join(dir, "polled")
			output := fmt.Sprintf(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":%v,"reset_time":%q}]}]}}}`, profile.remaining, profile.reset.Format(time.RFC3339))
			script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --log-file ] && [ \"$3\" = usage ] || exit 1\nprintf 'applyAuthResult: email=%%s\\n' %s > \"$2\"\nprintf '%%s' %s > %s\nprintf '%%s' %s\n",
				runnerShellQuote(profile.label), runnerShellQuote(profile.label), runnerShellQuote(marker), runnerShellQuote(output))
			if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := workflowconfig.AgentBackend{ID: "shared", Kind: workflowconfig.AgentBackendAntigravity, Provider: "google", Command: runnerShellQuote(command)}
			backend, err := buildAgentBackend(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := usage.PollProvider(t.Context(), cfg, backend, now); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(marker); err != nil || string(got) != profile.label {
				t.Fatalf("usage invocation marker = (%q, %v), want %q", got, err, profile.label)
			}
			snap := usage.SnapshotForIdentity(cfg.ID, workflowconfig.ProviderIdentity(cfg))
			if snap.AccountLabel != profile.label || firstPercent(snap.Windows) != profile.used || !snap.Windows[0].ResetAt.Equal(profile.reset) {
				t.Fatalf("usage = %+v, want %s at %v%% resetting at %v", snap, profile.label, profile.used, profile.reset)
			}
		})
	}
}

func TestPiPollUsesConfiguredCommandAuthDirectory(t *testing.T) {
	for _, test := range []struct {
		name        string
		parentAuth  bool
		envPrefix   string
		homeSubdir  string
		commandExpr string
	}{
		{name: "parent signed out"},
		{name: "parent signed into another account", parentAuth: true, envPrefix: "env "},
		{name: "unquoted HOME expansion", parentAuth: true, homeSubdir: "team-profile", commandExpr: "PI_CODING_AGENT_DIR=$HOME/team-profile"},
		{name: "unquoted braced HOME expansion", parentAuth: true, homeSubdir: "team-profile", commandExpr: "env PI_CODING_AGENT_DIR=${HOME}/team-profile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			parent := t.TempDir()
			selected := t.TempDir()
			if test.homeSubdir != "" {
				selected = filepath.Join(home, test.homeSubdir)
				if err := os.MkdirAll(selected, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("PI_CODING_AGENT_DIR", parent)
			writeAuth := func(dir, raw string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.parentAuth {
				writeAuth(parent, `{"anthropic":{"type":"api_key","key":"parent-fixture","email":"parent@example.com"}}`)
			}
			writeAuth(selected, `{"anthropic":{"type":"oauth","access":"selected-fixture","email":"selected@example.com"}}`)
			binary := filepath.Join(t.TempDir(), "pi")
			script := "#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf 'checked' > \"$PI_CODING_AGENT_DIR/checked\"\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			commandPrefix := test.envPrefix + "PI_CODING_AGENT_DIR=" + runnerShellQuote(selected)
			if test.commandExpr != "" {
				commandPrefix = test.commandExpr
			}
			cfg := workflowconfig.AgentBackend{
				ID: "pi", Kind: workflowconfig.AgentBackendPiAgent, Provider: "anthropic",
				Command: commandPrefix + " " + binary,
			}
			backend, err := buildAgentBackend(cfg)
			if err != nil {
				t.Fatal(err)
			}
			usage := &runner.ProviderUsage{}
			at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			if err := usage.PollProvider(t.Context(), cfg, backend, at); err != nil {
				t.Fatal(err)
			}
			snap := usage.SnapshotForIdentity(cfg.ID, workflowconfig.ProviderIdentity(cfg))
			if snap.Billing != "subscription" || snap.AccountLabel != "selected@example.com" || snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(at) {
				t.Fatalf("Pi observation = %+v, want the selected subscription", snap)
			}
			if _, err := os.Stat(filepath.Join(selected, "checked")); err != nil {
				t.Fatalf("configured Pi version probe: %v", err)
			}
		})
	}
}

func TestProviderDiscoveryKeepsSnapshotWhenLocalFileBecomesFIFO(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	for _, name := range []string{"WORKFLOW.md", "WORKFLOW.local.md", "detent.yaml", "detent.local.yaml", "AGENTS.md"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "WORKFLOW.md")
			raw := "---\nagents:\n  backends:\n    - id: example-agent\n      kind: pi_agent\n---\nExample workflow.\n"
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			fifo := filepath.Join(dir, "stalled-input")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			writer, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			var log bytes.Buffer
			var snapshot atomic.Pointer[providerprobe.ConfigurationSnapshot]
			cfg := globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workflow: path}}}
			configuration := func() globalconfig.Config { return cfg }
			usage := &runner.ProviderUsage{}
			roundDone := make(chan struct{})
			refresh := make(chan time.Time, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				providerprobe.RunPoller(ctx, providerprobe.Poller{
					Configuration: configuration, Usage: usage, PublishConfigs: snapshot.Store,
					Logger: slog.New(slog.NewTextHandler(&log, nil)),
					BuildBackend: func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerNoopBackend{}, nil
					},
					Jitter: func(interval time.Duration) time.Duration { return interval },
					NewTimer: func(time.Duration) (<-chan time.Time, func()) {
						select {
						case roundDone <- struct{}{}:
						case <-ctx.Done():
						}
						return refresh, func() {}
					},
				})
			}()
			defer func() {
				cancel()
				_ = writer.Close()
				<-done
			}()
			<-roundDone
			if err := os.Rename(fifo, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			refresh <- time.Time{}
			<-roundDone
			source := providerprobe.ReportsWithProbes(ctx, configuration, "example", time.Now, providerprobe.ReportProbes{
				Configs: snapshot.Load, Models: providerprobe.CachedModels(usage),
			}, usage)
			if reports, err := source(t.Context()); err != nil || len(reports) != 1 || reports[0].Backend != "example-agent" {
				t.Fatalf("heartbeat after failed discovery = (%+v, %v), want the prior backend", reports, err)
			}
			if strings.Count(log.String(), "provider workflow discovery failed") != 1 {
				t.Fatalf("discovery warnings = %q, want one failure", log.String())
			}
		})
	}
}

func TestCodexPollHandlesFIFOConfigAndCancelsProductionBuilder(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	t.Run("fifo config skips codex without blocking subsequent agent or shutdown", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		codexHome := filepath.Join(home, "codex-home")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(codexHome, "config.toml")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		writer, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Close() }()

		piDir := filepath.Join(home, "pi-home")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(`{"anthropic":{"type":"oauth","access":"fixture","email":"pi@example.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		piBinary := filepath.Join(t.TempDir(), "pi")
		if err := os.WriteFile(piBinary, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf 'pi 1.0.0\\n'\n"), 0o700); err != nil {
			t.Fatal(err)
		}

		workflowPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
		codexCmd := "CODEX_HOME=" + runnerShellQuote(codexHome) + " codex app-server"
		piCmd := "PI_CODING_AGENT_DIR=" + runnerShellQuote(piDir) + " " + piBinary
		raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-fifo\n      kind: codex\n      command: %q\n    - id: pi-next\n      kind: pi_agent\n      provider: anthropic\n      command: %q\n---\nExample workflow.\n", codexCmd, piCmd)
		if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		var log bytes.Buffer
		var snapshot atomic.Pointer[providerprobe.ConfigurationSnapshot]
		usage := &runner.ProviderUsage{}
		roundDone := make(chan struct{})
		done := make(chan struct{})
		at := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
		go func() {
			defer close(done)
			providerprobe.RunPoller(ctx, providerprobe.Poller{
				Configuration: func() globalconfig.Config {
					return globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workflow: workflowPath}}}
				},
				Usage:          usage,
				PublishConfigs: snapshot.Store,
				BuildBackend:   buildAgentBackendContext,
				Now:            func() time.Time { return at },
				Logger:         slog.New(slog.NewTextHandler(&log, nil)),
				Jitter:         func(interval time.Duration) time.Duration { return interval },
				NewTimer: func(time.Duration) (<-chan time.Time, func()) {
					select {
					case roundDone <- struct{}{}:
					case <-ctx.Done():
					}
					return make(chan time.Time), func() {}
				},
			})
		}()
		defer func() {
			cancel()
			<-done
		}()

		<-roundDone
		if strings.Count(log.String(), "provider status poll skipped") != 1 || !strings.Contains(log.String(), "codex-fifo") {
			t.Fatalf("poller log = %q, want one skip warning for codex-fifo", log.String())
		}
		var piCfg workflowconfig.AgentBackend
		if published := snapshot.Load(); published != nil {
			for _, candidate := range published.Backends {
				if candidate.ID == "pi-next" {
					piCfg = candidate
					break
				}
			}
		}
		if piCfg.ID != "pi-next" {
			t.Fatalf("published backends = %+v, want pi-next", snapshot.Load())
		}
		snap := usage.SnapshotForIdentity(piCfg.ID, workflowconfig.ProviderIdentity(piCfg))
		if snap.Billing != "subscription" || snap.AccountLabel != "pi@example.com" || !snap.StatusObservedAt.Equal(at) {
			t.Fatalf("subsequent pi observation = %+v, want authenticated observation at %v", snap, at)
		}
	})

	t.Run("cancellation stops production codex builder probe cleanly", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		codexHome := filepath.Join(home, "codex-home")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model = \"gpt-5\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"fixture"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		startedMarker := filepath.Join(t.TempDir(), "started")
		codexBinary := filepath.Join(t.TempDir(), "codex")
		script := fmt.Sprintf("#!/bin/sh\nprintf 'started' > %s\nwhile IFS= read -r _line; do :; done\n", runnerShellQuote(startedMarker))
		if err := os.WriteFile(codexBinary, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		workflowPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
		codexCmd := "CODEX_HOME=" + runnerShellQuote(codexHome) + " " + codexBinary + " app-server"
		raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-hang\n      kind: codex\n      command: %q\n---\nExample workflow.\n", codexCmd)
		if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		usage := &runner.ProviderUsage{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			providerprobe.RunPoller(ctx, providerprobe.Poller{
				Configuration: func() globalconfig.Config {
					return globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workflow: workflowPath}}}
				},
				Usage:        usage,
				BuildBackend: buildAgentBackendContext,
				Logger:       slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
			})
		}()
		defer func() {
			cancel()
			<-done
		}()

		testenv.WaitUntil(t, t.Context(), func() error {
			_, err := os.Stat(startedMarker)
			return err
		})
		cancel()
		<-done
	})

	t.Run("builder timeout aborts blocked backend and polls next backend", func(t *testing.T) {
		workflowPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
		raw := "---\nagents:\n  backends:\n    - id: codex-stalled\n      kind: codex\n      command: \"codex app-server\"\n    - id: pi-healthy\n      kind: pi_agent\n      provider: anthropic\n      command: \"pi\"\n---\nExample workflow.\n"
		if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			var log bytes.Buffer
			usage := &runner.ProviderUsage{}
			roundDone := make(chan struct{})
			done := make(chan struct{})
			at := time.Date(2026, 12, 10, 14, 30, 0, 0, time.UTC)
			var piPolled atomic.Int32
			go func() {
				defer close(done)
				providerprobe.RunPoller(ctx, providerprobe.Poller{
					Configuration: func() globalconfig.Config {
						return globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workflow: workflowPath}}}
					},
					Usage:   usage,
					Timeout: providerprobe.DefaultPollTimeout,
					Now:     func() time.Time { return at },
					Logger:  slog.New(slog.NewTextHandler(&log, nil)),
					BuildBackend: func(buildCtx context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						if backend.ID == "codex-stalled" {
							<-buildCtx.Done()
							return nil, buildCtx.Err()
						}
						piPolled.Add(1)
						return fakePollerNoopBackend{}, nil
					},
					Jitter: func(interval time.Duration) time.Duration { return interval },
					NewTimer: func(time.Duration) (<-chan time.Time, func()) {
						select {
						case roundDone <- struct{}{}:
						case <-ctx.Done():
						}
						return make(chan time.Time), func() {}
					},
				})
			}()
			defer func() {
				cancel()
				<-done
			}()

			synctest.Wait()
			time.Sleep(providerprobe.DefaultPollTimeout)
			<-roundDone
			if piPolled.Load() != 1 {
				t.Fatalf("subsequent backend polls = %d, want 1", piPolled.Load())
			}
			if strings.Count(log.String(), "provider status poll skipped") != 1 || !strings.Contains(log.String(), "codex-stalled") || !strings.Contains(log.String(), "error=timeout") {
				t.Fatalf("poller log = %q, want one timeout skip for codex-stalled", log.String())
			}
		})
	})
}

func TestProviderCapacityFileFIFOStalledOverridePreservesHeartbeatAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	validReport := providercapacity.Report{
		Billing:       "subscription",
		Provider:      "openai",
		Backend:       "codex",
		AccountAlias:  "example-runner",
		Models:        []string{"gpt-5"},
		MaxConcurrent: 4,
		Availability:  "available",
		ObservedAt:    now,
	}
	validJSON, err := json.Marshal([]providercapacity.Report{validReport})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("initial fifo override falls back to polled agents without failing heartbeat", func(t *testing.T) {
		dir := t.TempDir()
		fifo := filepath.Join(dir, "provider-capacity.json")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		writer, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Close() }()

		piDir := filepath.Join(dir, "pi-home")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(`{"anthropic":{"type":"oauth","access":"fixture","email":"pi@example.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		piBinary := filepath.Join(dir, "pi")
		if err := os.WriteFile(piBinary, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf 'pi 1.0.0\\n'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		workflowPath := filepath.Join(dir, "WORKFLOW.md")
		piCmd := "PI_CODING_AGENT_DIR=" + runnerShellQuote(piDir) + " " + piBinary
		raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: pi-healthy\n      kind: pi_agent\n      provider: anthropic\n      command: %q\n---\nExample workflow.\n", piCmd)
		if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		var log bytes.Buffer
		var snapshot atomic.Pointer[providerprobe.ConfigurationSnapshot]
		cfg := globalconfig.Config{
			Client:   globalconfig.HubClient{ProviderCapacityFile: fifo},
			Projects: []globalconfig.Project{{ID: "example", Workflow: workflowPath}},
		}
		configuration := func() globalconfig.Config { return cfg }
		usage := &runner.ProviderUsage{}
		roundDone := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			providerprobe.RunPoller(ctx, providerprobe.Poller{
				Configuration:  configuration,
				Usage:          usage,
				PublishConfigs: snapshot.Store,
				BuildBackend:   buildAgentBackendContext,
				Now:            func() time.Time { return now },
				Logger:         slog.New(slog.NewTextHandler(&log, nil)),
				Jitter:         func(interval time.Duration) time.Duration { return interval },
				NewTimer: func(time.Duration) (<-chan time.Time, func()) {
					select {
					case roundDone <- struct{}{}:
					case <-ctx.Done():
					}
					return make(chan time.Time), func() {}
				},
			})
		}()
		defer func() {
			cancel()
			<-done
		}()

		<-roundDone
		source := providerprobe.ReportsWithProbes(ctx, configuration, "example-runner", func() time.Time { return now }, providerprobe.ReportProbes{
			Configs: snapshot.Load, Models: providerprobe.CachedModels(usage),
		}, usage)
		reports, err := source(t.Context())
		if err != nil {
			t.Fatalf("heartbeat with stalled initial override error = %v, want nil", err)
		}
		if len(reports) != 1 || reports[0].Backend != "pi-healthy" || reports[0].AccountLabel != "pi@example.com" || reports[0].Billing != "subscription" {
			t.Fatalf("heartbeat reports = %+v, want polled pi-healthy report", reports)
		}
		if strings.Count(log.String(), "provider capacity file load failed") != 1 {
			t.Fatalf("override warnings = %q, want one failure", log.String())
		}
	})

	t.Run("valid override replaced by fifo keeps prior heartbeat reports", func(t *testing.T) {
		dir := t.TempDir()
		overridePath := filepath.Join(dir, "provider-capacity.json")
		if err := os.WriteFile(overridePath, validJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(dir, "stalled-override")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		writer, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Close() }()

		ctx, cancel := context.WithCancel(t.Context())
		var log bytes.Buffer
		var snapshot atomic.Pointer[providerprobe.ConfigurationSnapshot]
		cfg := globalconfig.Config{Client: globalconfig.HubClient{ProviderCapacityFile: overridePath}}
		configuration := func() globalconfig.Config { return cfg }
		usage := &runner.ProviderUsage{}
		roundDone := make(chan struct{})
		refresh := make(chan time.Time, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			providerprobe.RunPoller(ctx, providerprobe.Poller{
				Configuration:  configuration,
				Usage:          usage,
				PublishConfigs: snapshot.Store,
				Logger:         slog.New(slog.NewTextHandler(&log, nil)),
				BuildBackend: func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error) {
					return fakePollerNoopBackend{}, nil
				},
				Jitter: func(interval time.Duration) time.Duration { return interval },
				NewTimer: func(time.Duration) (<-chan time.Time, func()) {
					select {
					case roundDone <- struct{}{}:
					case <-ctx.Done():
					}
					return refresh, func() {}
				},
			})
		}()
		defer func() {
			cancel()
			<-done
		}()

		<-roundDone
		source := providerprobe.ReportsWithProbes(ctx, configuration, "example-runner", func() time.Time { return now }, providerprobe.ReportProbes{
			Configs: snapshot.Load, Models: providerprobe.CachedModels(usage),
		}, usage)
		if reports, err := source(t.Context()); err != nil || len(reports) != 1 || reports[0].Backend != "codex" || reports[0].Availability != "available" {
			t.Fatalf("initial heartbeat = (%+v, %v), want valid override report", reports, err)
		}

		if err := os.Rename(fifo, overridePath); err != nil {
			t.Fatal(err)
		}
		refresh <- time.Time{}
		<-roundDone

		if reports, err := source(t.Context()); err != nil || len(reports) != 1 || reports[0].Backend != "codex" || reports[0].Availability != "available" {
			t.Fatalf("heartbeat after override became fifo = (%+v, %v), want prior valid report", reports, err)
		}
		if strings.Count(log.String(), "provider capacity file load failed") != 1 {
			t.Fatalf("override warnings = %q, want one failure", log.String())
		}
	})
}
