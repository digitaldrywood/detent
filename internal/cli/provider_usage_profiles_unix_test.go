//go:build unix

package cli

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/runner"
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
		name       string
		parentAuth bool
		envPrefix  string
	}{
		{name: "parent signed out"},
		{name: "parent signed into another account", parentAuth: true, envPrefix: "env "},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent, selected := t.TempDir(), t.TempDir()
			t.Setenv("HOME", t.TempDir())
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
			cfg := workflowconfig.AgentBackend{
				ID: "pi", Kind: workflowconfig.AgentBackendPiAgent, Provider: "anthropic",
				Command: test.envPrefix + "PI_CODING_AGENT_DIR=" + runnerShellQuote(selected) + " " + binary,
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
			var snapshot atomic.Pointer[providerConfigurationSnapshot]
			cfg := globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workflow: path}}}
			configuration := func() globalconfig.Config { return cfg }
			usage := &runner.ProviderUsage{}
			roundDone := make(chan struct{})
			refresh := make(chan time.Time, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(ctx, providerUsagePoller{
					configuration: configuration, usage: usage, publishConfigs: snapshot.Store,
					logger: slog.New(slog.NewTextHandler(&log, nil)),
					buildBackend: func(workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerNoopBackend{}, nil
					},
					jitter: func(interval time.Duration) time.Duration { return interval },
					newTimer: func(time.Duration) (<-chan time.Time, func()) {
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
			source := runnerProviderReportsWithProbes(ctx, configuration, "example", time.Now, providerReportProbes{
				configs: snapshot.Load, models: cachedProviderModels(usage),
			}, usage)
			if reports, err := source(); err != nil || len(reports) != 1 || reports[0].Backend != "example-agent" {
				t.Fatalf("heartbeat after failed discovery = (%+v, %v), want the prior backend", reports, err)
			}
			if strings.Count(log.String(), "provider workflow discovery failed") != 1 {
				t.Fatalf("discovery warnings = %q, want one failure", log.String())
			}
		})
	}
}
