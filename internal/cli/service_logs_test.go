package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/service"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
	"github.com/digitaldrywood/detent/internal/testutil/fakehubscheduling"
)

func TestServiceLogRetention(t *testing.T) {
	t.Parallel()
	for _, manager := range []service.ManagerName{service.ManagerLaunchd, service.ManagerSystemd, service.ManagerScheduledTask} {
		t.Run(string(manager), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stdout := openServiceLogFixture(t, outPath)
				defer stdout.Close()
				stderr := openServiceLogFixture(t, errPath)
				defer stderr.Close()
				inherited := openServiceLogFixture(t, errPath)
				defer inherited.Close()
				for _, path := range []string{configPath, filepath.Join(root, "identity.json"), filepath.Join(root, "source.go"), filepath.Join(root, "worker-artifact"), filepath.Join(root, "logs", "unrelated.log")} {
					if err := os.WriteFile(path, []byte("untouched"), 0o600); err != nil {
						t.Fatal(err)
					}
					defer assertServiceLogText(t, path, "untouched")
				}
				write := func(index int) {
					t.Helper()
					for streamIndex, stream := range []*os.File{stdout, inherited} {
						if _, err := fmt.Fprintf(stream, "%s%08d%08d", strings.Repeat("x", 64), streamIndex, index); err != nil {
							t.Fatal(err)
						}
					}
				}
				write(0)
				stop := startServiceLogRetention(t.Context(), string(manager), configPath, logRotation{MaxSizeBytes: 16, MaxBackups: 2}, stdout, stderr)
				defer stop()
				for streamIndex, path := range []string{outPath, errPath} {
					assertServiceLogText(t, path, "")
					assertServiceLogText(t, path+".1", fmt.Sprintf("%08d00000000", streamIndex))
				}
				for index := 1; index <= 4; index++ {
					write(index)
					time.Sleep(serviceLogRetentionInterval)
					synctest.Wait()
				}
				for streamIndex, path := range []string{outPath, errPath} {
					assertServiceLogText(t, path, "")
					assertServiceLogText(t, path+".1", fmt.Sprintf("%08d00000004", streamIndex))
					assertServiceLogText(t, path+".2", fmt.Sprintf("%08d00000003", streamIndex))
					if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
						t.Fatalf("unexpected third backup: %v", err)
					}
					for _, file := range []struct {
						path string
						mode os.FileMode
					}{{path, 0o640}, {path + ".1", 0o600}, {path + ".2", 0o600}} {
						info, err := os.Stat(file.path)
						if err != nil || info.Mode().Perm() != file.mode {
							t.Fatalf("log permissions: %v, %v", info, err)
						}
					}
				}
				for _, stream := range []*os.File{stdout, inherited} {
					if _, err := stream.WriteString("continued"); err != nil {
						t.Fatal(err)
					}
				}
				assertServiceLogText(t, outPath, "continued")
				assertServiceLogText(t, errPath, "continued")
			})
		})
	}
}

func TestServiceLogRetentionSkipsOtherOutput(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"manual", "journal", "different file", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			path, _ := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			if _, err := stream.WriteString("original output"); err != nil {
				t.Fatal(err)
			}
			manager := string(service.ManagerLaunchd)
			switch scenario {
			case "manual":
				manager = string(service.ManagerManual)
			case "journal":
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				defer writer.Close()
				stream = writer
			case "different file":
				stream = openServiceLogFixture(t, filepath.Join(root, "other.log"))
				defer stream.Close()
			case "symlink":
				target := filepath.Join(root, "source.go")
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			stop := startServiceLogRetention(t.Context(), manager, configPath, logRotation{MaxSizeBytes: 1, MaxBackups: 2}, stream, nil)
			stop()
			assertServiceLogText(t, path, "original output")
			if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
				t.Fatalf("unexpected snapshot: %v", err)
			}
		})
	}
}

func TestServiceLogRetentionFiniteDefaults(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"unlimited size", "disabled history"} {
		t.Run(scenario, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "global.yaml")
			path, _ := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			rotation := logRotation{MaxSizeBytes: 1}
			if scenario == "unlimited size" {
				rotation = logRotation{MaxBackups: 2}
				if err := stream.Truncate(int64(defaultRuntimeLogMaxSizeBytes) + 1); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stream.WriteString("recent"); err != nil {
				t.Fatal(err)
			}
			stop := startServiceLogRetention(context.Background(), string(service.ManagerSystemd), configPath, rotation, stream, nil)
			stop()
			assertServiceLogText(t, path, "")
			info, err := os.Stat(path + ".1")
			wantSize := int64(1)
			if scenario == "unlimited size" {
				wantSize = int64(defaultRuntimeLogMaxSizeBytes)
			}
			if err != nil || info.Size() != wantSize {
				t.Fatalf("snapshot size: %v, %v", info, err)
			}
		})
	}
}

func TestServiceLogRetentionSnapshotFailurePreservesOutput(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"backup path", "copy", "close"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "service.err.log")
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			if _, err := stream.WriteString("diagnostic stderr"); err != nil {
				t.Fatal(err)
			}
			rotation := logRotation{MaxSizeBytes: 4, MaxBackups: 2}
			copySnapshot := io.Copy
			if scenario == "backup path" {
				rotation.MaxBackups = 1
				if err := os.Mkdir(path+".1", 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path+".1", "unrelated"), []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				for index, text := range []string{"newer", "older"} {
					if err := os.WriteFile(rotatedLogPath(path, index+1), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				copySnapshot = func(writer io.Writer, reader io.Reader) (int64, error) {
					if scenario == "copy" {
						written, err := io.Copy(writer, io.LimitReader(reader, 2))
						if err != nil {
							return written, err
						}
						return written, io.ErrShortWrite
					}
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					return written, writer.(io.Closer).Close()
				}
			}
			log := serviceLog{path: path, stream: stream}
			for range 3 {
				if err := log.retainWithCopy(rotation, copySnapshot); err == nil {
					t.Fatal("retention succeeded with a snapshot failure")
				}
				assertServiceLogText(t, path, "diagnostic stderr")
				if scenario == "backup path" {
					assertServiceLogText(t, filepath.Join(path+".1", "unrelated"), "untouched")
				} else {
					assertServiceLogText(t, path+".1", "newer")
					assertServiceLogText(t, path+".2", "older")
				}
				entries, err := os.ReadDir(filepath.Dir(path))
				wantEntries := rotation.MaxBackups + 1
				if err != nil || len(entries) != wantEntries {
					t.Fatalf("files after failed retention = %v, %v; want %d files", entries, err, wantEntries)
				}
			}
			if _, err := stream.WriteString(" still writable"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, path, "diagnostic stderr still writable")
			if scenario != "backup path" {
				if err := log.retain(rotation); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, path+".1", "able")
				assertServiceLogText(t, path+".2", "ewer")
				if _, err := stream.WriteString("continued"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "continued")
			}
		})
	}
}

func openServiceLogFixture(t *testing.T, path string) *os.File {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stream, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func assertServiceLogText(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("log %s = %q, %v; want %q", filepath.Base(path), data, err, want)
	}
}

func TestScheduledTaskBootLogs(t *testing.T) {
	t.Parallel()
	for _, manager := range []service.ManagerName{service.ManagerScheduledTask, service.ManagerManual} {
		t.Run(string(manager), func(t *testing.T) {
			t.Parallel()
			configPath := filepath.Join(t.TempDir(), "runner config", "global.yaml")
			if err := globalconfig.Write(configPath, globalconfig.Config{APIVersion: globalconfig.APIVersion, Kind: globalconfig.Kind, Global: globalconfig.Settings{MaxConcurrentAgents: 2, Scheduling: globalconfig.SchedulingWeighted}, Projects: []globalconfig.Project{}}); err != nil {
				t.Fatal(err)
			}
			outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			for _, path := range []string{outPath, errPath} {
				stream := openServiceLogFixture(t, path)
				if _, err := stream.WriteString("prior\n"); err != nil {
					t.Fatal(err)
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
			}
			var consoleOut, consoleErr strings.Builder
			cmd := NewRootCommand(t.Context(), func(opts *options) {
				opts.lookupEnv = func(key string) string {
					if key == service.ManagerEnvironment {
						return string(manager)
					}
					return ""
				}
			}, WithLoggerFunc(func(_ RuntimeSettings, stdout, stderr io.Writer, _ bool) *slog.LevelVar {
				if _, err := io.WriteString(stdout, "stdout\n"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(stderr, "stderr\n"); err != nil {
					t.Fatal(err)
				}
				return nil
			}), WithBootFunc(func(_ context.Context, cfg BootConfig) error {
				if _, err := io.WriteString(cfg.Output, "boot\n"); err != nil {
					t.Fatal(err)
				}
				if manager == service.ManagerScheduledTask {
					if cfg.Output != cfg.serviceStdout || cfg.serviceStderr == nil {
						t.Fatal("boot did not receive service streams")
					}
					stop := startServiceLogRetention(t.Context(), string(manager), configPath, logRotation{MaxSizeBytes: 7, MaxBackups: 1}, cfg.serviceStdout, cfg.serviceStderr)
					stop()
					assertServiceLogText(t, outPath, "")
					assertServiceLogText(t, outPath+".1", "t\nboot\n")
					assertServiceLogText(t, errPath, "")
					assertServiceLogText(t, errPath+".1", "stderr\n")
					if _, err := io.WriteString(cfg.Output, "after rotation\n"); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}))
			cmd.SetOut(&consoleOut)
			cmd.SetErr(&consoleErr)
			cmd.SetArgs([]string{"--config", configPath, "--headless"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if manager == service.ManagerScheduledTask {
				assertServiceLogText(t, outPath, "after rotation\n")
				if consoleOut.Len() != 0 || consoleErr.Len() != 0 {
					t.Fatalf("service output escaped to console: %q, %q", consoleOut.String(), consoleErr.String())
				}
			} else {
				assertServiceLogText(t, outPath, "prior\n")
				assertServiceLogText(t, errPath, "prior\n")
				if consoleOut.String() != "stdout\nboot\n" || consoleErr.String() != "stderr\n" {
					t.Fatalf("manual output = %q, %q", consoleOut.String(), consoleErr.String())
				}
			}
		})
	}
}

func TestEnrolledServiceLogRetentionLifecycle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		manager   service.ManagerName
		openFlags int
	}{
		{name: "launchd non-append", manager: service.ManagerLaunchd, openFlags: os.O_CREATE | os.O_WRONLY},
		{name: "systemd append", manager: service.ManagerSystemd, openFlags: os.O_CREATE | os.O_WRONLY | os.O_APPEND},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
				t.Fatal(err)
			}
			unrelated := filepath.Join(filepath.Dir(outPath), "unrelated.log")
			if err := os.WriteFile(unrelated, []byte("keep-me"), 0o600); err != nil {
				t.Fatal(err)
			}

			openStream := func(path string) *os.File {
				t.Helper()
				f, err := os.OpenFile(path, tc.openFlags, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				return f
			}

			stdout := openStream(outPath)
			stderr := openStream(errPath)
			if _, err := stdout.WriteString(strings.Repeat("o", 40) + "OUT-START-TAIL!!"); err != nil {
				t.Fatal(err)
			}
			if _, err := stderr.WriteString(strings.Repeat("e", 40) + "ERR-START-TAIL!!"); err != nil {
				t.Fatal(err)
			}
			for _, excess := range []string{errPath + ".3", errPath + ".4"} {
				if err := os.WriteFile(excess, []byte("excess backup"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			const (
				budget     = 16
				maxBackups = 2
			)
			cfg := BootConfig{
				Mode: BootModeRunning,
				Global: globalconfig.Config{
					Path:   configPath,
					Global: globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
					Client: globalconfig.HubClient{URL: "http://127.0.0.1:1"},
				},
				Runtime:                     RuntimeSettings{LogMaxSizeBytes: RuntimeIntValue{Value: budget}, LogMaxBackups: RuntimeIntValue{Value: maxBackups}},
				serviceManager:              tc.manager,
				serviceManagerSet:           true,
				serviceStdout:               stdout,
				serviceStderr:               stderr,
				serviceLogRetentionInterval: 5 * time.Millisecond,
			}

			// Verify defaultBoot runs retention on BootModeRunning before hub startup.
			_ = defaultBoot(t.Context(), cfg)
			assertServiceLogText(t, outPath, "")
			assertServiceLogText(t, outPath+".1", "OUT-START-TAIL!!")
			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, errPath+".1", "ERR-START-TAIL!!")
			for _, excess := range []string{errPath + ".3", errPath + ".4"} {
				if _, err := os.Stat(excess); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("excess backup %s still exists: %v", filepath.Base(excess), err)
				}
			}

			// Subsequent write on launchd non-append stream must start at offset 0 with no NUL sparse hole.
			if _, err := stderr.WriteString("post-boot"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(errPath)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.ContainsRune(data, 0) || string(data) != "post-boot" {
				t.Fatalf("post-boot stderr = %q, want exact %q with no sparse NUL bytes", data, "post-boot")
			}

			// Run live enrolled startRemoteRunner, write over budget, wait for local maintenance pass.
			runCtx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- startRemoteRunner(runCtx, cfg, func(context.Context, globalconfig.Config, string, ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
					return &fakehubscheduling.Source{Connector: fakehub.New(fakehub.Config{})}, nil
				})
			}()

			if _, err := stderr.WriteString(strings.Repeat("m", 40) + "MAINT-LOG-TAIL!!"); err != nil {
				t.Fatal(err)
			}
			waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer waitCancel()
			testenv.WaitUntil(t, waitCtx, func() error {
				b1, err := os.ReadFile(errPath + ".1")
				if err != nil {
					return err
				}
				if string(b1) != "MAINT-LOG-TAIL!!" {
					return fmt.Errorf("backup .1 = %q", b1)
				}
				active, err := os.ReadFile(errPath)
				if err != nil {
					return err
				}
				if len(active) != 0 {
					return fmt.Errorf("active len = %d", len(active))
				}
				return nil
			})
			assertServiceLogText(t, errPath+".2", "ERR-START-TAIL!!")
			if _, err := os.Stat(errPath + ".3"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected third backup during maintenance: %v", err)
			}

			if _, err := stderr.WriteString("after-maint"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "after-maint")

			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("startRemoteRunner() = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdout.Close(), stderr.Close()); err != nil {
				t.Fatal(err)
			}

			// Simulate service restart with pre-existing over-budget stream and excess backup.
			stdout = openStream(outPath)
			defer stdout.Close()
			stderr = openStream(errPath)
			defer stderr.Close()
			if _, err := stderr.WriteString(strings.Repeat("r", 40) + "RESTART-TAIL-99!"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(errPath+".1", []byte(strings.Repeat("z", 40)+"TRIMMED-BACKUP!!"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(errPath+".5", []byte("stale-excess"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.serviceStdout = stdout
			cfg.serviceStderr = stderr
			_ = defaultBoot(t.Context(), cfg)

			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, errPath+".1", "RESTART-TAIL-99!")
			assertServiceLogText(t, errPath+".2", "TRIMMED-BACKUP!!")
			for _, excess := range []string{errPath + ".3", errPath + ".5"} {
				if _, err := os.Stat(excess); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("excess backup %s survived restart: %v", filepath.Base(excess), err)
				}
			}
			if _, err := stderr.WriteString("post-restart"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "post-restart")
			assertServiceLogText(t, unrelated, "keep-me")
		})
	}
}

func TestServiceLogRetentionLeavesForeignAndHardlinkedPathsUntouched(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"symlink dir", "replaced active", "hardlink active", "symlink backup slot", "hardlink backup slot", "symlink excess backup"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			logDir := filepath.Dir(errPath)
			foreign := filepath.Join(root, "foreign.txt")
			if err := os.WriteFile(foreign, []byte("foreign-content-over-budget"), 0o600); err != nil {
				t.Fatal(err)
			}

			var stream *os.File
			switch scenario {
			case "symlink dir":
				targetDir := filepath.Join(root, "target-logs")
				if err := os.MkdirAll(targetDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(targetDir, logDir); err != nil {
					t.Fatal(err)
				}
				stream = openServiceLogFixture(t, filepath.Join(targetDir, "service.err.log"))
				defer stream.Close()
				if _, err := stream.WriteString("symlink-dir-over-budget"); err != nil {
					t.Fatal(err)
				}
			case "replaced active":
				stream = openServiceLogFixture(t, errPath)
				defer stream.Close()
				if _, err := stream.WriteString("old-inode-over-budget"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(errPath, filepath.Join(root, "moved.log")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(errPath, []byte("replacement-over-budget"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "hardlink active":
				if err := os.MkdirAll(logDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(foreign, errPath); err != nil {
					t.Fatal(err)
				}
				var err error
				stream, err = os.OpenFile(errPath, os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
			case "symlink backup slot":
				stream = openServiceLogFixture(t, errPath)
				defer stream.Close()
				if _, err := stream.WriteString("active-over-budget"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, errPath+".1"); err != nil {
					t.Fatal(err)
				}
			case "hardlink backup slot":
				stream = openServiceLogFixture(t, errPath)
				defer stream.Close()
				if _, err := stream.WriteString("active-over-budget"); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(foreign, errPath+".1"); err != nil {
					t.Fatal(err)
				}
			case "symlink excess backup":
				stream = openServiceLogFixture(t, errPath)
				defer stream.Close()
				if _, err := stream.WriteString("active-over-budget"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, errPath+".3"); err != nil {
					t.Fatal(err)
				}
			}

			stop := startServiceLogRetention(t.Context(), string(service.ManagerLaunchd), configPath, logRotation{MaxSizeBytes: 8, MaxBackups: 2}, nil, stream)
			stop()

			assertServiceLogText(t, foreign, "foreign-content-over-budget")
			switch scenario {
			case "symlink dir":
				assertServiceLogText(t, filepath.Join(root, "target-logs", "service.err.log"), "symlink-dir-over-budget")
			case "replaced active":
				assertServiceLogText(t, errPath, "replacement-over-budget")
			case "hardlink active":
				assertServiceLogText(t, errPath, "foreign-content-over-budget")
			case "symlink backup slot":
				info, err := os.Lstat(errPath + ".1")
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("symlink backup slot was modified: %v, %v", info, err)
				}
				assertServiceLogText(t, errPath, "active-over-budget")
			case "hardlink backup slot":
				info, err := os.Lstat(errPath + ".1")
				if err != nil || !info.Mode().IsRegular() {
					t.Fatalf("hardlink backup slot was modified: %v, %v", info, err)
				}
				assertServiceLogText(t, errPath, "active-over-budget")
			case "symlink excess backup":
				info, err := os.Lstat(errPath + ".3")
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("symlink excess backup was modified: %v, %v", info, err)
				}
			}
		})
	}
}

func TestServiceLogRetentionCursorPrunesSparseExcessAcrossPasses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	configPath := filepath.Join(root, "global.yaml")
	_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	stream := openServiceLogFixture(t, errPath)
	defer stream.Close()

	logDir := filepath.Dir(errPath)
	for i := range maxServiceLogScanEntries + 20 {
		name := fmt.Sprintf("unrelated-%04d.txt", i)
		if err := os.WriteFile(filepath.Join(logDir, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sparseBackup := errPath + ".99"
	if err := os.WriteFile(sparseBackup, []byte("sparse-excess"), 0o600); err != nil {
		t.Fatal(err)
	}

	log := serviceLog{path: errPath, stream: stream, cursor: &serviceLogDirCursor{}}
	defer func() {
		if err := log.cursor.close(); err != nil {
			t.Fatal(err)
		}
	}()
	for range 4 {
		if err := log.retain(logRotation{MaxSizeBytes: 16, MaxBackups: 2}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(sparseBackup); errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	if _, err := os.Stat(sparseBackup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sparse excess backup survived bounded cursor passes: %v", err)
	}
}

func TestRootCommandWiresServiceManagerAndStreams(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	if err := globalconfig.Write(configPath, globalconfig.Config{
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global:     globalconfig.Settings{MaxConcurrentAgents: 2, Scheduling: globalconfig.SchedulingWeighted},
		Projects:   []globalconfig.Project{},
	}); err != nil {
		t.Fatal(err)
	}
	outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	stdout := openServiceLogFixture(t, outPath)
	defer stdout.Close()
	stderr := openServiceLogFixture(t, errPath)
	defer stderr.Close()

	var envKey, envVal string
	var wantManager service.ManagerName
	switch runtime.GOOS {
	case "darwin":
		envKey, envVal, wantManager = "XPC_SERVICE_NAME", service.LaunchdLabel("detent.runner"), service.ManagerLaunchd
	case "linux":
		envKey, envVal, wantManager = "INVOCATION_ID", "unit-invocation-1", service.ManagerSystemd
	default:
		envKey, envVal, wantManager = service.ManagerEnvironment, string(service.ManagerLaunchd), service.ManagerLaunchd
	}

	var got BootConfig
	cmd := NewRootCommand(t.Context(), func(opts *options) {
		opts.lookupEnv = func(key string) string {
			if key == envKey {
				return envVal
			}
			return ""
		}
	}, WithBootFunc(func(_ context.Context, cfg BootConfig) error {
		got = cfg
		return nil
	}))
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetArgs([]string{"--config", configPath, "--headless"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !got.serviceManagerSet || got.serviceManager != wantManager {
		t.Fatalf("serviceManager = (%q, set=%t), want (%q, true)", got.serviceManager, got.serviceManagerSet, wantManager)
	}
	if got.serviceStdout != stdout || got.serviceStderr != stderr {
		t.Fatalf("service streams = (%v, %v), want (%v, %v)", got.serviceStdout, got.serviceStderr, stdout, stderr)
	}
}
