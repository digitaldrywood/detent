package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/instancelock"
	"github.com/digitaldrywood/detent/internal/update"
)

func TestControllerStartDecisionMatrix(t *testing.T) {
	t.Parallel()

	installMethods := []update.InstallSource{
		update.InstallSourceRelease,
		update.InstallSourceHomebrew,
		update.InstallSourceGoInstall,
		update.InstallSourceDevelopment,
	}
	for _, installMethod := range installMethods {
		for _, servicePresent := range []bool{false, true} {
			for _, running := range []bool{false, true} {
				name := string(installMethod) + "/present=" + boolName(servicePresent) + "/running=" + boolName(running)
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					state := StateStopped
					if running {
						state = StateRunning
					}
					manager := &serviceManagerStub{inspection: Inspection{Present: servicePresent, State: state, PID: 42}}
					controller := controllerForTest(t, Config{
						Install: update.InstallInfo{Source: installMethod},
						Manager: manager,
						InspectManual: func(string) (Inspection, error) {
							if servicePresent {
								return Inspection{State: StateStopped}, nil
							}
							return Inspection{State: state, PID: 84}, nil
						},
					})

					result, err := controller.Start(t.Context(), StartOptions{})
					if err != nil {
						t.Fatalf("Start() error = %v", err)
					}
					switch {
					case servicePresent && running:
						assertStartResult(t, result, ActionAlreadyActive, ManagerSystemd, 42)
					case servicePresent:
						assertStartResult(t, result, ActionStarted, ManagerSystemd, 42)
						if manager.startCalls != 1 {
							t.Fatalf("start calls = %d, want 1", manager.startCalls)
						}
					case running:
						assertStartResult(t, result, ActionAlreadyActive, ManagerManual, 84)
					case !servicePresent:
						assertStartResult(t, result, ActionNeedsInstall, ManagerSystemd, 0)
					}
				})
			}
		}
	}
}

func TestControllerStartInstallsAndRestarts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		inspection    Inspection
		opts          StartOptions
		wantAction    Action
		wantInstall   int
		wantStart     int
		wantRestart   int
		wantWait      int
		definitionSet bool
	}{
		{
			name:          "installs missing service",
			inspection:    Inspection{State: StateStopped},
			opts:          StartOptions{Install: true},
			wantAction:    ActionInstalled,
			wantInstall:   1,
			wantStart:     1,
			definitionSet: true,
		},
		{
			name:        "restarts running service",
			inspection:  Inspection{Present: true, State: StateRunning, PID: 42},
			opts:        StartOptions{Restart: true},
			wantAction:  ActionRestarted,
			wantRestart: 1,
		},
		{
			name:       "waits for stopping service",
			inspection: Inspection{Present: true, State: StateStopping, PID: 42},
			wantAction: ActionStarted,
			wantStart:  1,
			wantWait:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager := &serviceManagerStub{inspection: tt.inspection}
			controller := controllerForTest(t, Config{
				Manager: manager,
				InspectManual: func(string) (Inspection, error) {
					return Inspection{State: StateStopped}, nil
				},
			})
			result, err := controller.Start(t.Context(), tt.opts)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			if result.Action != tt.wantAction {
				t.Fatalf("Action = %q, want %q", result.Action, tt.wantAction)
			}
			if manager.installCalls != tt.wantInstall || manager.startCalls != tt.wantStart || manager.restartCalls != tt.wantRestart || manager.waitCalls != tt.wantWait {
				t.Fatalf("calls = install:%d start:%d restart:%d wait:%d", manager.installCalls, manager.startCalls, manager.restartCalls, manager.waitCalls)
			}
			if got := result.Definition != nil; got != tt.definitionSet {
				t.Fatalf("Definition set = %t, want %t", got, tt.definitionSet)
			}
		})
	}
}

func TestControllerRefusesManualRestart(t *testing.T) {
	t.Parallel()

	controller := controllerForTest(t, Config{
		Manager: &serviceManagerStub{inspection: Inspection{State: StateStopped}},
		InspectManual: func(string) (Inspection, error) {
			return Inspection{State: StateRunning, PID: 84}, nil
		},
	})
	result, err := controller.Start(t.Context(), StartOptions{Restart: true})
	if !errors.Is(err, ErrManualRestart) {
		t.Fatalf("Start() error = %v, want %v", err, ErrManualRestart)
	}
	assertStartResult(t, result, ActionAlreadyActive, ManagerManual, 84)
}

func TestControllerStatusReportsManagedAndManualStates(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		managed        Inspection
		manual         Inspection
		wantManager    ManagerName
		wantExpected   bool
		wantRunning    bool
		wantPID        int
		wantUptimeSecs int64
	}{
		{
			name:           "managed running",
			managed:        Inspection{Present: true, State: StateRunning, PID: 42, StartedAt: now.Add(-time.Hour)},
			wantManager:    ManagerSystemd,
			wantExpected:   true,
			wantRunning:    true,
			wantPID:        42,
			wantUptimeSecs: 3600,
		},
		{
			name:         "managed stopped",
			managed:      Inspection{Present: true, State: StateStopped},
			wantManager:  ManagerSystemd,
			wantExpected: true,
		},
		{
			name:        "manual running",
			manual:      Inspection{State: StateRunning, PID: 84},
			wantManager: ManagerManual,
			wantRunning: true,
			wantPID:     84,
		},
		{
			name:        "manual stopped",
			manual:      Inspection{State: StateStopped},
			wantManager: ManagerManual,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			controller := controllerForTest(t, Config{
				Install:      update.InstallInfo{Source: update.InstallSourceRelease},
				Version:      "v1.2.3",
				AutoUpdate:   "apply enabled",
				DashboardURL: "http://localhost:4000",
				ConfigPath:   "/tmp/global.yaml",
				Manager:      &serviceManagerStub{inspection: tt.managed},
				InspectManual: func(string) (Inspection, error) {
					return tt.manual, nil
				},
				Now: func() time.Time { return now },
			})
			status, err := controller.Status(t.Context())
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if status.ServiceManager != tt.wantManager || status.Expected != tt.wantExpected || status.Running() != tt.wantRunning || status.PID != tt.wantPID || status.UptimeSeconds != tt.wantUptimeSecs {
				t.Fatalf("Status() = %#v", status)
			}
			if status.InstallMethod != update.InstallSourceRelease || status.Version != "v1.2.3" || status.AutoUpdate != "apply enabled" || status.DashboardURL != "http://localhost:4000" {
				t.Fatalf("metadata = %#v", status)
			}
		})
	}
}

func TestStatusRunningRequiresRunningState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		state State
		want  bool
	}{
		{state: StateStopped, want: false},
		{state: StateStarting, want: false},
		{state: StateRunning, want: true},
		{state: StateStopping, want: false},
	}
	for _, tt := range tests {
		if got := (Status{State: tt.state}).Running(); got != tt.want {
			t.Errorf("Running() for %q = %t, want %t", tt.state, got, tt.want)
		}
	}
}

func TestManagerFromProcessEnvironment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		goos string
		env  map[string]string
		want ManagerName
	}{
		{name: "legacy systemd definition", goos: "linux", env: map[string]string{"INVOCATION_ID": "test-invocation"}, want: ManagerSystemd},
		{name: "Windows Scheduled Task", goos: "windows", env: map[string]string{ManagerEnvironment: string(ManagerScheduledTask)}, want: ManagerScheduledTask},
		{
			name: "explicit manager",
			goos: "darwin",
			env:  map[string]string{ManagerEnvironment: string(ManagerLaunchd)},
			want: ManagerLaunchd,
		},
		{
			name: "legacy launchd definition",
			goos: "darwin",
			env:  map[string]string{launchdServiceEnvironment: LaunchdLabel(DefaultName)},
			want: ManagerLaunchd,
		},
		{
			name: "named runner definition",
			goos: "darwin",
			env:  map[string]string{launchdServiceEnvironment: LaunchdLabel("detent.runner")},
			want: ManagerLaunchd,
		},
		{
			name: "unrelated XPC service",
			goos: "darwin",
			env:  map[string]string{launchdServiceEnvironment: "application.com.example.client"},
		},
		{
			name: "non-macOS process",
			goos: "linux",
			env:  map[string]string{launchdServiceEnvironment: LaunchdLabel(DefaultName)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := ManagerFromProcessEnvironment(tt.goos, func(key string) (string, bool) {
				value, ok := tt.env[key]
				return value, ok
			})
			if got != tt.want {
				t.Fatalf("ManagerFromProcessEnvironment() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInspectManualUsesInstanceLock(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "detent.db.lock")
	lock, err := instancelock.Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	inspection, err := inspectManual(path)
	if err != nil {
		t.Fatalf("inspectManual() error = %v", err)
	}
	if inspection.State != StateRunning || inspection.PID != os.Getpid() || inspection.StartedAt.IsZero() {
		t.Fatalf("inspection = %#v", inspection)
	}
}

func TestProcessStartedAt(t *testing.T) {
	t.Parallel()

	startedAt := processStartedAt(t.Context(), func(_ context.Context, name string, args ...string) (string, error) {
		if name != "ps" || !reflect.DeepEqual(args, []string{"-o", "lstart=", "-p", "42"}) {
			t.Fatalf("command = %s %#v", name, args)
		}
		return "Thu Jul 16 10:30:00 2026\n", nil
	}, 42)
	if startedAt.IsZero() || startedAt.Hour() != 10 || startedAt.Minute() != 30 {
		t.Fatalf("processStartedAt() = %v", startedAt)
	}
}

func controllerForTest(t *testing.T, cfg Config) *Controller {
	t.Helper()
	controller, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return controller
}

func assertStartResult(t *testing.T, got StartResult, action Action, manager ManagerName, pid int) {
	t.Helper()
	if got.Action != action || got.Manager.Name != manager || got.PID != pid {
		t.Fatalf("StartResult = %#v, want action=%q manager=%q pid=%d", got, action, manager, pid)
	}
}

func boolName(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

type serviceManagerStub struct {
	inspection   Inspection
	inspectErr   error
	installErr   error
	startErr     error
	restartErr   error
	waitErr      error
	installCalls int
	startCalls   int
	restartCalls int
	waitCalls    int
}

func (s *serviceManagerStub) Info() ManagerInfo {
	return ManagerInfo{Name: ManagerSystemd, Scope: "user", Unit: SystemdUnit(DefaultName), DefinitionPath: "/tmp/detent.service"}
}

func (s *serviceManagerStub) Definition() Definition {
	return Definition{Path: "/tmp/detent.service", Content: "unit\n"}
}

func (s *serviceManagerStub) Inspect(context.Context) (Inspection, error) {
	return s.inspection, s.inspectErr
}

func (s *serviceManagerStub) Install(context.Context) (Definition, error) {
	s.installCalls++
	return s.Definition(), s.installErr
}

func (s *serviceManagerStub) Start(context.Context) error {
	s.startCalls++
	return s.startErr
}

func (s *serviceManagerStub) Restart(context.Context) error {
	s.restartCalls++
	return s.restartErr
}

func (s *serviceManagerStub) WaitStopped(context.Context) error {
	s.waitCalls++
	return s.waitErr
}

func TestWriteDefinitionDoesNotOverwrite(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "service", "detent.service")
	definition := Definition{Path: path, Content: "first\n"}
	if err := writeDefinition(definition); err != nil {
		t.Fatalf("writeDefinition() error = %v", err)
	}
	if err := writeDefinition(Definition{Path: path, Content: "second\n"}); err == nil {
		t.Fatal("writeDefinition() error = nil, want existing-file error")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if strings.TrimSpace(string(raw)) != "first" {
		t.Fatalf("contents = %q, want first", raw)
	}
}

func TestServiceNamesSelectDistinctDefinitions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, label, unit, plist, userUnit string
	}{
		{name: "", label: "com.digitaldrywood.detent", unit: "detent.service", plist: "com.digitaldrywood.detent.plist", userUnit: "detent.service"},
		{name: "detent", label: "com.digitaldrywood.detent", unit: "detent.service", plist: "com.digitaldrywood.detent.plist", userUnit: "detent.service"},
		{name: "detent.runner", label: "com.digitaldrywood.detent.runner", unit: "detent.runner.service", plist: "com.digitaldrywood.detent.runner.plist", userUnit: "detent.runner.service"},
		{name: "detent.runner-example", label: "com.digitaldrywood.detent.runner-example", unit: "detent.runner-example.service", plist: "com.digitaldrywood.detent.runner-example.plist", userUnit: "detent.runner-example.service"},
	} {
		t.Run(test.label, func(t *testing.T) {
			t.Parallel()
			if got := LaunchdLabel(test.name); got != test.label {
				t.Fatalf("LaunchdLabel(%q) = %q, want %q", test.name, got, test.label)
			}
			if got := SystemdUnit(test.name); got != test.unit {
				t.Fatalf("SystemdUnit(%q) = %q, want %q", test.name, got, test.unit)
			}
			home := t.TempDir()
			cfg := normalizeConfig(Config{Name: test.name, HomeDir: home, BinaryPath: "/usr/local/bin/detent", ConfigPath: "/cfg/global.yaml"})
			launchd := newLaunchdManager(cfg)
			if launchd.Info().Unit != test.label || filepath.Base(launchd.Definition().Path) != test.plist || !strings.Contains(launchd.Definition().Content, "<string>"+test.label+"</string>") {
				t.Fatalf("launchd info = %+v", launchd.Info())
			}
			plist := strings.Join(strings.Fields(launchd.Definition().Content), " ")
			for _, want := range []string{
				"<key>RunAtLoad</key> <true/>",
				"<key>KeepAlive</key> <dict> <key>SuccessfulExit</key> <false/> </dict>",
			} {
				if !strings.Contains(plist, want) {
					t.Fatalf("launchd restart policy missing %q:\n%s", want, launchd.Definition().Content)
				}
			}
			systemd := newSystemdManager(cfg)
			if systemd.Info().Unit != test.unit || filepath.Base(systemd.userPath) != test.userUnit {
				t.Fatalf("systemd info = %+v path %s", systemd.Info(), systemd.userPath)
			}
			unit := systemd.Definition().Content
			if !strings.Contains(unit, "\nRestart=on-failure\n") {
				t.Fatalf("systemd restart policy does not restart failures:\n%s", unit)
			}
			for _, forbidden := range []string{"SuccessExitStatus=", "RestartPreventExitStatus="} {
				if strings.Contains(unit, forbidden) {
					t.Fatalf("systemd restart policy exempts failures with %q:\n%s", forbidden, unit)
				}
			}
		})
	}
}

func TestWriteDefinitionRejectsNonRegularServiceLogs(t *testing.T) {
	t.Parallel()
	managers := []ManagerName{ManagerLaunchd, ManagerSystemd}
	for _, managerName := range managers {
		t.Run(string(managerName), func(t *testing.T) {
			t.Parallel()
			newManager := func(home, configPath string, runCommand CommandRunner) Manager {
				cfg := normalizeConfig(Config{
					Name:            "detent.runner",
					HomeDir:         home,
					BinaryPath:      "/usr/local/bin/detent",
					ConfigPath:      configPath,
					UserSystemdPath: filepath.Join(home, ".config", "systemd", "user", SystemdUnit("detent.runner")),
					RunCommand:      runCommand,
				})
				if managerName == ManagerLaunchd {
					return newLaunchdManager(cfg)
				}
				return newSystemdManager(cfg)
			}

			t.Run("valid installation", func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				home := filepath.Join(root, "home")
				installDir := filepath.Join(root, "install-a")
				configPath := filepath.Join(installDir, "global.yaml")
				if err := os.MkdirAll(installDir, 0o700); err != nil {
					t.Fatal(err)
				}
				mgr := newManager(home, configPath, func(context.Context, string, ...string) (string, error) {
					return "", nil
				})
				def, err := mgr.Install(t.Context())
				if err != nil {
					t.Fatalf("Install() error = %v", err)
				}
				if _, err := os.Stat(def.Path); err != nil {
					t.Fatalf("definition file missing after Install(): %v", err)
				}
				outPath, errPath := LogPaths(Config{ConfigPath: configPath})
				for _, path := range []string{outPath, errPath} {
					info, err := os.Lstat(path)
					if err != nil || !info.Mode().IsRegular() {
						t.Fatalf("created log %s = %v, %v; want regular file", filepath.Base(path), info, err)
					}
					logRoot, err := os.OpenRoot(filepath.Dir(path))
					if err != nil {
						t.Fatal(err)
					}
					wantID, ok := FileIdentityInRoot(logRoot, filepath.Base(path), info)
					if !ok || wantID == "" {
						_ = logRoot.Close()
						t.Fatalf("FileIdentityInRoot(%s) failed", filepath.Base(path))
					}
					wantInstallID, idErr := ActiveLogInstallIdentity(filepath.Dir(path), filepath.Base(path))
					if idErr != nil {
						_ = logRoot.Close()
						t.Fatalf("ActiveLogInstallIdentity(%s) error = %v", filepath.Base(path), idErr)
					}
					gotMarker, exists, valid, readErr := ReadActiveLogMarkerInRoot(logRoot, filepath.Base(path))
					_ = logRoot.Close()
					wantMarker := ActiveLogMarker{InstallID: wantInstallID, FileID: wantID}
					if readErr != nil || !exists || !valid || gotMarker != wantMarker {
						t.Fatalf("ReadActiveLogMarkerInRoot(%s) = (%+v, %v, %v, %v); want (%+v, true, true, nil)", filepath.Base(path), gotMarker, exists, valid, readErr, wantMarker)
					}
				}
			})

			for _, scenario := range []string{"symlink", "hard link", "directory", "symlinked log directory"} {
				t.Run(scenario, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					home := filepath.Join(root, "home")
					var configPath string
					var verifyUntouched func()
					switch scenario {
					case "symlinked log directory":
						installA := filepath.Join(root, "install-a")
						installB := filepath.Join(root, "install-b")
						logsB := filepath.Join(installB, "logs")
						if err := os.MkdirAll(installA, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(logsB, 0o700); err != nil {
							t.Fatal(err)
						}
						outB, errB := LogPaths(Config{ConfigPath: filepath.Join(installB, "global.yaml")})
						seeded := map[string]string{
							outB:        "install-b-stdout",
							errB:        "install-b-stderr",
							errB + ".1": "install-b-backup-1",
							errB + ".3": "install-b-backup-3",
						}
						for path, body := range seeded {
							if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
								t.Fatal(err)
							}
						}
						if err := os.Symlink(logsB, filepath.Join(installA, "logs")); err != nil {
							t.Fatal(err)
						}
						configPath = filepath.Join(installA, "global.yaml")
						verifyUntouched = func() {
							for path, want := range seeded {
								data, readErr := os.ReadFile(path)
								if readErr != nil || string(data) != want {
									t.Fatalf("install-b %s = %q, %v; want %q", filepath.Base(path), data, readErr, want)
								}
							}
						}
					case "hard link":
						installA := filepath.Join(root, "install-a")
						installB := filepath.Join(root, "install-b")
						if err := os.MkdirAll(filepath.Join(installA, "logs"), 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(filepath.Join(installB, "logs"), 0o700); err != nil {
							t.Fatal(err)
						}
						configPath = filepath.Join(installA, "global.yaml")
						_, errA := LogPaths(Config{ConfigPath: configPath})
						_, errB := LogPaths(Config{ConfigPath: filepath.Join(installB, "global.yaml")})
						wantErrB := strings.Repeat("b", 64) + "install-b-stderr"
						if err := os.WriteFile(errB, []byte(wantErrB), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Link(errB, errA); err != nil {
							t.Fatal(err)
						}
						verifyUntouched = func() {
							data, readErr := os.ReadFile(errB)
							if readErr != nil || string(data) != wantErrB {
								t.Fatalf("install-b stderr = %q, %v; want %q", data, readErr, wantErrB)
							}
						}
					default:
						installDir := filepath.Join(root, "install-a")
						logsDir := filepath.Join(installDir, "logs")
						if err := os.MkdirAll(logsDir, 0o700); err != nil {
							t.Fatal(err)
						}
						configPath = filepath.Join(installDir, "global.yaml")
						_, errPath := LogPaths(Config{ConfigPath: configPath})
						foreign := filepath.Join(root, "foreign.txt")
						if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
							t.Fatal(err)
						}
						if scenario == "symlink" {
							if err := os.Symlink(foreign, errPath); err != nil {
								t.Fatal(err)
							}
						} else {
							if err := os.Mkdir(errPath, 0o700); err != nil {
								t.Fatal(err)
							}
						}
						verifyUntouched = func() {
							data, readErr := os.ReadFile(foreign)
							if readErr != nil || string(data) != "untouched" {
								t.Fatalf("foreign file = %q, %v; want untouched", data, readErr)
							}
						}
					}

					commandCalled := false
					mgr := newManager(home, configPath, func(context.Context, string, ...string) (string, error) {
						commandCalled = true
						return "", nil
					})
					defPath := mgr.Definition().Path
					if _, err := mgr.Install(t.Context()); err == nil {
						t.Fatalf("Install() succeeded for %s, want error", scenario)
					}
					if commandCalled {
						t.Fatalf("Install() invoked service manager command despite %s", scenario)
					}
					if _, statErr := os.Stat(defPath); !os.IsNotExist(statErr) {
						t.Fatalf("definition file created despite %s: %v", scenario, statErr)
					}
					verifyUntouched()
				})
			}
		})
	}
}

func TestSingleLinkInRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regularPath := filepath.Join(dir, "regular.log")
	if err := os.WriteFile(regularPath, []byte("single"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkedTarget := filepath.Join(dir, "target.log")
	if err := os.WriteFile(linkedTarget, []byte("linked"), 0o600); err != nil {
		t.Fatal(err)
	}
	hardLinkPath := filepath.Join(dir, "hardlink.log")
	if err := os.Link(linkedTarget, hardLinkPath); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(dir, "symlink.log")
	if err := os.Symlink(regularPath, symlinkPath); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Fatalf("close root: %v", err)
		}
	}()

	cases := []struct {
		name string
		want bool
	}{
		{name: "regular.log", want: true},
		{name: "hardlink.log", want: false},
		{name: "target.log", want: false},
		{name: "symlink.log", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := root.Lstat(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if got := SingleLinkInRoot(root, tc.name, info); got != tc.want {
				t.Fatalf("SingleLinkInRoot(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestOpenRegularServiceLogDirectoryReplacementLeavesSecondInstallUntouched(t *testing.T) {
	t.Parallel()
	scenarios := []string{
		"replaced before open root with directory",
		"replaced before open root with symlink",
		"replaced before open file with directory",
		"existing log removed before open",
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			installA := filepath.Join(root, "install-a")
			installB := filepath.Join(root, "install-b")
			logsA := filepath.Join(installA, "logs")
			logsB := filepath.Join(installB, "logs")
			movedLogsA := filepath.Join(installA, "logs-moved")
			if err := os.MkdirAll(logsA, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(logsB, 0o700); err != nil {
				t.Fatal(err)
			}
			sentinelB := filepath.Join(logsB, "unrelated.log")
			if err := os.WriteFile(sentinelB, []byte("install-b-untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			logPathA := filepath.Join(logsA, "service.err.log")
			logPathB := filepath.Join(logsB, "service.err.log")

			if scenario == "existing log removed before open" {
				if err := os.WriteFile(logPathA, []byte("existing"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			swapToSecondInstall := func(useSymlink bool) {
				if err := os.Rename(logsA, movedLogsA); err != nil {
					t.Fatal(err)
				}
				if useSymlink {
					if err := os.Symlink(logsB, logsA); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := os.Rename(logsB, logsA); err != nil {
					t.Fatal(err)
				}
			}

			var beforeOpenRoot, beforeOpenFile func()
			switch scenario {
			case "replaced before open root with directory":
				beforeOpenRoot = func() { swapToSecondInstall(false) }
			case "replaced before open root with symlink":
				beforeOpenRoot = func() { swapToSecondInstall(true) }
			case "replaced before open file with directory":
				beforeOpenFile = func() { swapToSecondInstall(false) }
			case "existing log removed before open":
				beforeOpenFile = func() {
					if err := os.Remove(logPathA); err != nil {
						t.Fatal(err)
					}
				}
			}

			file, err := openRegularServiceLogWithHooks(logPathA, beforeOpenRoot, beforeOpenFile, nil)
			if err == nil {
				_ = file.Close()
				t.Fatalf("openRegularServiceLogWithHooks(%s) succeeded, want error", scenario)
			}

			switch scenario {
			case "replaced before open root with symlink":
				if _, statErr := os.Lstat(logPathB); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("second installation log created through symlink replacement: %v", statErr)
				}
				data, readErr := os.ReadFile(sentinelB)
				if readErr != nil || string(data) != "install-b-untouched" {
					t.Fatalf("second installation sentinel = %q, %v; want install-b-untouched", data, readErr)
				}
			case "replaced before open root with directory", "replaced before open file with directory":
				if _, statErr := os.Lstat(logPathA); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("second installation moved to %s received created log: %v", logsA, statErr)
				}
				data, readErr := os.ReadFile(filepath.Join(logsA, "unrelated.log"))
				if readErr != nil || string(data) != "install-b-untouched" {
					t.Fatalf("second installation sentinel = %q, %v; want install-b-untouched", data, readErr)
				}
			case "existing log removed before open":
				if _, statErr := os.Lstat(logPathA); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("existing-log open unexpectedly recreated removed log: %v", statErr)
				}
			}
		})
	}
}

func TestOpenRegularServiceLogActiveMarkerOwnership(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "logs")
	logPath := filepath.Join(dir, "service.err.log")

	created, err := OpenRegularServiceLog(logPath)
	if err != nil {
		t.Fatalf("initial OpenRegularServiceLog() error = %v", err)
	}
	createdInfo, err := created.Stat()
	if err != nil {
		_ = created.Close()
		t.Fatal(err)
	}
	createdID, ok := FileIdentity(created, createdInfo)
	if !ok || createdID == "" {
		_ = created.Close()
		t.Fatal("FileIdentity(created) returned empty")
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}

	reopenedSame, err := OpenRegularServiceLog(logPath)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(same) error = %v", err)
	}
	if err := reopenedSame.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(logPath, filepath.Join(t.TempDir(), "orig.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("foreign replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	foreignInfo, err := os.Lstat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenRegularServiceLog(logPath); err == nil {
		_ = reopened.Close()
		t.Fatal("OpenRegularServiceLog(replaced) succeeded on mismatched active log identity, want error")
	}
	afterInfo, err := os.Lstat(logPath)
	if err != nil || !os.SameFile(foreignInfo, afterInfo) {
		t.Fatalf("foreign replacement identity changed after refused open: err=%v", err)
	}
	foreignData, err := os.ReadFile(logPath)
	if err != nil || string(foreignData) != "foreign replacement" {
		t.Fatalf("foreign replacement content = %q, %v; want %q", foreignData, err, "foreign replacement")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	wantInstallID, err := ActiveLogInstallIdentity(dir, "service.err.log")
	if err != nil {
		t.Fatalf("ActiveLogInstallIdentity() error = %v", err)
	}
	gotMarker, exists, valid, err := ReadActiveLogMarkerInRoot(root, "service.err.log")
	wantCreated := ActiveLogMarker{InstallID: wantInstallID, FileID: createdID}
	if err != nil || !exists || !valid || gotMarker != wantCreated {
		t.Fatalf("active marker after refused foreign replacement = (%+v, %v, %v, %v); want original %+v", gotMarker, exists, valid, err, wantCreated)
	}

	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	recreated, err := OpenRegularServiceLog(logPath)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(recreate) error = %v", err)
	}
	recreatedInfo, err := recreated.Stat()
	if err != nil {
		_ = recreated.Close()
		t.Fatal(err)
	}
	recreatedID, ok := FileIdentity(recreated, recreatedInfo)
	if !ok || recreatedID == "" || recreatedID == createdID {
		_ = recreated.Close()
		t.Fatalf("recreatedID = %q, createdID = %q; want distinct non-empty identity", recreatedID, createdID)
	}
	if err := recreated.Close(); err != nil {
		t.Fatal(err)
	}
	gotMarker, exists, valid, err = ReadActiveLogMarkerInRoot(root, "service.err.log")
	wantRecreated := ActiveLogMarker{InstallID: wantInstallID, FileID: recreatedID}
	if err != nil || !exists || !valid || gotMarker != wantRecreated {
		t.Fatalf("active marker after recreation = (%+v, %v, %v, %v); want %+v", gotMarker, exists, valid, err, wantRecreated)
	}

	markerPath := filepath.Join(dir, ActiveLogMarkerName("service.err.log"))
	if err := os.WriteFile(markerPath, []byte("invalid marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenRegularServiceLog(logPath); err == nil {
		_ = f.Close()
		t.Fatal("OpenRegularServiceLog(existing) succeeded with invalid active marker, want error")
	}

	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	foreignTarget := filepath.Join(t.TempDir(), "foreign-target")
	if err := os.WriteFile(foreignTarget, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreignTarget, markerPath); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenRegularServiceLog(logPath); err == nil {
		_ = f.Close()
		t.Fatal("OpenRegularServiceLog() succeeded with symlinked active marker, want error")
	}
	if _, err := os.Lstat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("logPath after refused symlink-marker create = %v, want os.ErrNotExist", err)
	}
	data, err := os.ReadFile(foreignTarget)
	if err != nil || string(data) != "untouched" {
		t.Fatalf("foreign target = %q, %v; want untouched", data, err)
	}

	pairRoot := t.TempDir()
	dirA := filepath.Join(pairRoot, "install-a", "logs")
	dirB := filepath.Join(pairRoot, "install-b", "logs")
	logA := filepath.Join(dirA, "service.err.log")
	logB := filepath.Join(dirB, "service.err.log")
	fileA, err := OpenRegularServiceLog(logA)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(install-a) error = %v", err)
	}
	if err := fileA.Close(); err != nil {
		t.Fatal(err)
	}
	fileB, err := OpenRegularServiceLog(logB)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(install-b) error = %v", err)
	}
	if _, err := fileB.WriteString("install-b-payload"); err != nil {
		_ = fileB.Close()
		t.Fatal(err)
	}
	infoB, err := fileB.Stat()
	if err != nil {
		_ = fileB.Close()
		t.Fatal(err)
	}
	fileIDB, ok := FileIdentity(fileB, infoB)
	if !ok || fileIDB == "" {
		_ = fileB.Close()
		t.Fatal("FileIdentity(install-b) returned empty")
	}
	installIDB, err := ActiveLogInstallIdentity(dirB, "service.err.log")
	if err != nil {
		_ = fileB.Close()
		t.Fatalf("ActiveLogInstallIdentity(install-b) error = %v", err)
	}
	if err := fileB.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(dirA); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dirB, dirA); err != nil {
		t.Fatal(err)
	}

	if f, err := OpenRegularServiceLog(logA); err == nil {
		_ = f.Close()
		t.Fatal("OpenRegularServiceLog(replaced-dir) succeeded on another installation's log directory, want error")
	}
	movedInfo, err := os.Lstat(logA)
	if err != nil || !os.SameFile(infoB, movedInfo) {
		t.Fatalf("replaced-dir log identity changed after refused open: err=%v", err)
	}
	movedData, err := os.ReadFile(logA)
	if err != nil || string(movedData) != "install-b-payload" {
		t.Fatalf("replaced-dir log content = %q, %v; want %q", movedData, err, "install-b-payload")
	}
	replacedRoot, err := os.OpenRoot(dirA)
	if err != nil {
		t.Fatal(err)
	}
	defer replacedRoot.Close()
	wantBMarker := ActiveLogMarker{InstallID: installIDB, FileID: fileIDB}
	gotBMarker, exists, valid, err := ReadActiveLogMarkerInRoot(replacedRoot, "service.err.log")
	if err != nil || !exists || !valid || gotBMarker != wantBMarker {
		t.Fatalf("replaced-dir marker after refused reopen = (%+v, %v, %v, %v); want %+v", gotBMarker, exists, valid, err, wantBMarker)
	}

	if err := os.Remove(logA); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenRegularServiceLog(logA); err == nil {
		_ = f.Close()
		t.Fatal("OpenRegularServiceLog(recreate in replaced-dir) succeeded with another installation's marker, want error")
	}
	if _, err := os.Lstat(logA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("logA after refused foreign-marker recreate = %v, want os.ErrNotExist", err)
	}
	gotBMarker, exists, valid, err = ReadActiveLogMarkerInRoot(replacedRoot, "service.err.log")
	if err != nil || !exists || !valid || gotBMarker != wantBMarker {
		t.Fatalf("replaced-dir marker after refused recreate = (%+v, %v, %v, %v); want %+v", gotBMarker, exists, valid, err, wantBMarker)
	}

	raceDir := filepath.Join(t.TempDir(), "race-logs")
	raceLog := filepath.Join(raceDir, "service.err.log")
	raceMarker := filepath.Join(raceDir, ActiveLogMarkerName("service.err.log"))
	foreignMarkerContent := "active " + installIDB + " foreign-file-id\n"
	if f, err := openRegularServiceLogWithHooks(raceLog, nil, func() {
		if writeErr := os.WriteFile(raceMarker, []byte(foreignMarkerContent), 0o600); writeErr != nil {
			t.Errorf("write concurrent foreign marker: %v", writeErr)
		}
	}, nil); err == nil {
		_ = f.Close()
		t.Fatal("openRegularServiceLogWithHooks(concurrent foreign marker) succeeded, want error")
	}
	if _, err := os.Lstat(raceLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("raceLog after concurrent foreign-marker refusal = %v, want os.ErrNotExist", err)
	}
	raceMarkerData, err := os.ReadFile(raceMarker)
	if err != nil || string(raceMarkerData) != foreignMarkerContent {
		t.Fatalf("raceMarker after concurrent refusal = %q, %v; want %q", raceMarkerData, err, foreignMarkerContent)
	}

	existingDir := filepath.Join(t.TempDir(), "existing-logs")
	if err := os.MkdirAll(existingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	existingLog := filepath.Join(existingDir, "service.err.log")
	if err := os.WriteFile(existingLog, []byte("existing-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	existingBeforeInfo, err := os.Lstat(existingLog)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 257 {
		if err := os.WriteFile(filepath.Join(existingDir, fmt.Sprintf("unrelated-%03d.log", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upgradedFile, err := OpenRegularServiceLog(existingLog)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(existing unmarked) error = %v, want upgrade preserving unproven file", err)
	}
	if _, err := upgradedFile.WriteString("new-stream-line\n"); err != nil {
		_ = upgradedFile.Close()
		t.Fatal(err)
	}
	upgradedInfo, err := upgradedFile.Stat()
	if err != nil {
		_ = upgradedFile.Close()
		t.Fatal(err)
	}
	upgradedID, ok := FileIdentity(upgradedFile, upgradedInfo)
	if !ok || upgradedID == "" {
		_ = upgradedFile.Close()
		t.Fatal("FileIdentity(upgradedFile) failed")
	}
	if err := upgradedFile.Close(); err != nil {
		t.Fatal(err)
	}
	if os.SameFile(existingBeforeInfo, upgradedInfo) {
		t.Fatal("OpenRegularServiceLog(existing unmarked) reused unproven inode instead of creating a new owned stream")
	}
	newStreamData, err := os.ReadFile(existingLog)
	if err != nil || string(newStreamData) != "new-stream-line\n" {
		t.Fatalf("upgraded active log contents = %q, %v; want new-stream-line\\n", newStreamData, err)
	}
	existingInstallID, err := ActiveLogInstallIdentity(existingDir, "service.err.log")
	if err != nil {
		t.Fatal(err)
	}
	existingRoot, err := os.OpenRoot(existingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer existingRoot.Close()
	gotUpgradedMarker, exists, valid, err := ReadActiveLogMarkerInRoot(existingRoot, "service.err.log")
	wantUpgradedMarker := ActiveLogMarker{InstallID: existingInstallID, FileID: upgradedID}
	if err != nil || !exists || !valid || gotUpgradedMarker != wantUpgradedMarker {
		t.Fatalf("ReadActiveLogMarkerInRoot(upgraded) = (%+v, %v, %v, %v); want (%+v, true, true, nil)", gotUpgradedMarker, exists, valid, err, wantUpgradedMarker)
	}
	existingEntries, err := os.ReadDir(existingDir)
	if err != nil {
		t.Fatal(err)
	}
	var preservedPath string
	for _, entry := range existingEntries {
		if strings.HasPrefix(entry.Name(), "service.err.log.preserved-") {
			if preservedPath != "" {
				t.Fatalf("found multiple preserved unmarked logs: %s and %s", preservedPath, entry.Name())
			}
			preservedPath = filepath.Join(existingDir, entry.Name())
		}
	}
	if preservedPath == "" {
		t.Fatal("expected unmarked pre-existing log to be preserved aside")
	}
	preservedInfo, err := os.Lstat(preservedPath)
	if err != nil || !os.SameFile(existingBeforeInfo, preservedInfo) {
		t.Fatalf("preserved unmarked log identity changed: err=%v", err)
	}
	if preservedData, err := os.ReadFile(preservedPath); err != nil || string(preservedData) != "existing-content" {
		t.Fatalf("preserved unmarked log contents = %q, %v; want existing-content", preservedData, err)
	}

	// FileIdentity must stay stable across writes and Truncate(0), and a stale marker
	// that shares the same (dev, ino) with a different creation stamp must fail closed.
	reuseDir := filepath.Join(t.TempDir(), "reuse-logs")
	reuseLogPath := filepath.Join(reuseDir, "service.err.log")
	reuseFile, err := OpenRegularServiceLog(reuseLogPath)
	if err != nil {
		t.Fatalf("OpenRegularServiceLog(reuse) error = %v", err)
	}
	reuseInfo1, err := reuseFile.Stat()
	if err != nil {
		_ = reuseFile.Close()
		t.Fatal(err)
	}
	reuseID1, ok := FileIdentity(reuseFile, reuseInfo1)
	if !ok || reuseID1 == "" {
		_ = reuseFile.Close()
		t.Fatal("FileIdentity(reuse) returned empty")
	}
	if _, err := reuseFile.WriteString("some-log-output\n"); err != nil {
		_ = reuseFile.Close()
		t.Fatal(err)
	}
	if err := reuseFile.Truncate(0); err != nil {
		_ = reuseFile.Close()
		t.Fatal(err)
	}
	reuseInfo2, err := reuseFile.Stat()
	if err != nil {
		_ = reuseFile.Close()
		t.Fatal(err)
	}
	reuseID2, ok := FileIdentity(reuseFile, reuseInfo2)
	if !ok || reuseID2 != reuseID1 {
		_ = reuseFile.Close()
		t.Fatalf("FileIdentity changed across write+truncate: got %q, want %q", reuseID2, reuseID1)
	}
	if err := reuseFile.Close(); err != nil {
		t.Fatal(err)
	}
	if parts := strings.Split(reuseID1, "_"); len(parts) > 2 {
		reuseInstallID, err := ActiveLogInstallIdentity(reuseDir, "service.err.log")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(reuseLogPath, []byte("foreign-reused-inode-content"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleID := strings.Join(parts[:len(parts)-2], "_") + "_1_1"
		if staleID == reuseID1 {
			staleID = strings.Join(parts[:len(parts)-2], "_") + "_2_2"
		}
		reuseMarkerPath := filepath.Join(reuseDir, ActiveLogMarkerName("service.err.log"))
		if err := os.WriteFile(reuseMarkerPath, []byte("active "+reuseInstallID+" "+staleID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if f, err := OpenRegularServiceLog(reuseLogPath); err == nil {
			_ = f.Close()
			t.Fatal("OpenRegularServiceLog accepted stale reused-inode marker")
		}
		if data, readErr := os.ReadFile(reuseLogPath); readErr != nil || string(data) != "foreign-reused-inode-content" {
			t.Fatalf("foreign file after stale reused-inode marker = %q, %v; want foreign-reused-inode-content", data, readErr)
		}
	}

	for _, tc := range []struct {
		name     string
		existing bool
		id       string
		ok       bool
	}{
		{name: "new-log-identity-false", existing: false, id: "", ok: false},
		{name: "new-log-identity-empty", existing: false, id: "", ok: true},
		{name: "existing-log-identity-false", existing: true, id: "", ok: false},
		{name: "existing-log-identity-empty", existing: true, id: "", ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "logs")
			logPath := filepath.Join(dir, "service.err.log")
			markerPath := filepath.Join(dir, ActiveLogMarkerName("service.err.log"))
			if tc.existing {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(logPath, []byte("prior-content"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f, err := openRegularServiceLogWithHooks(logPath, nil, nil, func(*os.File, os.FileInfo) (string, bool) {
				return tc.id, tc.ok
			})
			if err == nil {
				_ = f.Close()
				t.Fatalf("openRegularServiceLogWithHooks(%s) succeeded, want error", tc.name)
			}
			if _, markerErr := os.Lstat(markerPath); !errors.Is(markerErr, os.ErrNotExist) {
				t.Fatalf("active marker after failed identity lookup = %v, want os.ErrNotExist", markerErr)
			}
			if tc.existing {
				data, readErr := os.ReadFile(logPath)
				if readErr != nil || string(data) != "prior-content" {
					t.Fatalf("existing log after failed identity lookup = %q, %v; want prior-content", data, readErr)
				}
			} else if _, statErr := os.Lstat(logPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("newly created log after failed identity lookup = %v, want os.ErrNotExist", statErr)
			}
		})
	}
}

func TestMoveFileNoReplaceInRootDirectoryReplacement(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	logsA := filepath.Join(rootDir, "logs-a")
	logsB := filepath.Join(rootDir, "logs-b")
	movedLogsA := filepath.Join(rootDir, "logs-a-moved")
	if err := os.MkdirAll(logsA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logsB, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsA, "from.log"), []byte("from-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsA, "existing.log"), []byte("existing-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsB, "from.log"), []byte("from-b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsB, "to.log"), []byte("to-b"), 0o600); err != nil {
		t.Fatal(err)
	}

	dirRoot, err := os.OpenRoot(logsA)
	if err != nil {
		t.Fatal(err)
	}
	defer dirRoot.Close()

	if err := MoveFileNoReplaceInRoot(dirRoot, "from.log", "existing.log"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("MoveFileNoReplaceInRoot(existing) error = %v, want os.ErrExist", err)
	}
	if err := MoveFileNoReplaceInRoot(dirRoot, "missing.log", "to.log"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MoveFileNoReplaceInRoot(missing) error = %v, want os.ErrNotExist", err)
	}

	if runtime.GOOS == "windows" {
		if err := os.Rename(logsA, movedLogsA); err == nil {
			t.Fatal("os.Rename succeeded on open os.Root directory on windows, want sharing violation")
		}
		if err := MoveFileNoReplaceInRoot(dirRoot, "from.log", "to.log"); err != nil {
			t.Fatalf("MoveFileNoReplaceInRoot(from.log -> to.log) error = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(logsA, "from.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("original from.log still exists after handle-bound move: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(logsA, "to.log")); err != nil || string(data) != "from-a" {
			t.Fatalf("original dir to.log = %q, %v; want from-a", data, err)
		}
		if data, err := os.ReadFile(filepath.Join(logsB, "from.log")); err != nil || string(data) != "from-b" {
			t.Fatalf("other dir from.log = %q, %v; want from-b", data, err)
		}
		if data, err := os.ReadFile(filepath.Join(logsB, "to.log")); err != nil || string(data) != "to-b" {
			t.Fatalf("other dir to.log = %q, %v; want to-b", data, err)
		}
		return
	}

	if err := os.Rename(logsA, movedLogsA); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(logsB, logsA); err != nil {
		t.Fatal(err)
	}

	if err := MoveFileNoReplaceInRoot(dirRoot, "from.log", "to.log"); err != nil {
		t.Fatalf("MoveFileNoReplaceInRoot(after dir swap) error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(movedLogsA, "from.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original from.log still exists after handle-bound move: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(movedLogsA, "to.log")); err != nil || string(data) != "from-a" {
		t.Fatalf("original dir to.log = %q, %v; want from-a", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(logsA, "from.log")); err != nil || string(data) != "from-b" {
		t.Fatalf("replacement dir from.log = %q, %v; want from-b", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(logsA, "to.log")); err != nil || string(data) != "to-b" {
		t.Fatalf("replacement dir to.log = %q, %v; want to-b", data, err)
	}
}

func TestUpgradeUnmarkedServiceLogInRootPreserveRollback(t *testing.T) {
	t.Parallel()

	t.Run("foreign-replacement", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "logs")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		const base = "service.err.log"
		logPath := filepath.Join(dir, base)
		if err := os.WriteFile(logPath, []byte("legacy-content"), 0o600); err != nil {
			t.Fatal(err)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		existingInfo, err := os.Lstat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		installID, err := ActiveLogInstallIdentity(dir, base)
		if err != nil {
			t.Fatal(err)
		}
		dirRoot, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirRoot.Close()

		var preservedPath string
		var replacementInfo os.FileInfo
		upgraded, err := upgradeUnmarkedServiceLogInRootWithHook(dir, dirInfo, dirRoot, base, installID, existingInfo, func(preservedName string) {
			preservedPath = filepath.Join(dir, preservedName)
			movedAside := filepath.Join(dir, "legacy-moved-aside")
			if renameErr := os.Rename(preservedPath, movedAside); renameErr != nil {
				t.Fatalf("rename preserved log aside: %v", renameErr)
			}
			if writeErr := os.WriteFile(preservedPath, []byte("foreign-replacement"), 0o600); writeErr != nil {
				t.Fatalf("write foreign replacement: %v", writeErr)
			}
			var statErr error
			replacementInfo, statErr = os.Lstat(preservedPath)
			if statErr != nil {
				t.Fatalf("lstat foreign replacement: %v", statErr)
			}
		})
		if err == nil || upgraded {
			t.Fatalf("upgradeUnmarkedServiceLogInRootWithHook(foreign replacement) = (%v, %v), want (false, error)", upgraded, err)
		}
		if preservedPath == "" || replacementInfo == nil {
			t.Fatal("preserve hook did not run")
		}
		afterPreservedInfo, err := os.Lstat(preservedPath)
		if err != nil {
			t.Fatalf("foreign replacement missing from %s: %v", preservedPath, err)
		}
		if !os.SameFile(replacementInfo, afterPreservedInfo) {
			t.Fatal("foreign replacement identity changed at preserved path")
		}
		if data, readErr := os.ReadFile(preservedPath); readErr != nil || string(data) != "foreign-replacement" {
			t.Fatalf("foreign replacement content = %q, %v; want foreign-replacement", data, readErr)
		}
		if _, err := os.Lstat(logPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("active log path %s after foreign replacement rollback = %v, want os.ErrNotExist", logPath, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, ActiveLogMarkerName(base))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("active marker after foreign replacement rollback = %v, want os.ErrNotExist", err)
		}
	})

	t.Run("original-file-gained-hard-link", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "logs")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		const base = "service.err.log"
		logPath := filepath.Join(dir, base)
		if err := os.WriteFile(logPath, []byte("legacy-content"), 0o600); err != nil {
			t.Fatal(err)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		existingInfo, err := os.Lstat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		installID, err := ActiveLogInstallIdentity(dir, base)
		if err != nil {
			t.Fatal(err)
		}
		dirRoot, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirRoot.Close()

		var preservedPath string
		upgraded, err := upgradeUnmarkedServiceLogInRootWithHook(dir, dirInfo, dirRoot, base, installID, existingInfo, func(preservedName string) {
			preservedPath = filepath.Join(dir, preservedName)
			if linkErr := os.Link(preservedPath, filepath.Join(dir, "extra-link")); linkErr != nil {
				t.Fatalf("link preserved log: %v", linkErr)
			}
		})
		if err == nil || upgraded {
			t.Fatalf("upgradeUnmarkedServiceLogInRootWithHook(hard link) = (%v, %v), want (false, error)", upgraded, err)
		}
		if preservedPath == "" {
			t.Fatal("preserve hook did not run")
		}
		restoredInfo, err := os.Lstat(logPath)
		if err != nil {
			t.Fatalf("restored legacy log missing from %s: %v", logPath, err)
		}
		if !os.SameFile(existingInfo, restoredInfo) {
			t.Fatal("restored legacy log does not match original file identity")
		}
		if data, readErr := os.ReadFile(logPath); readErr != nil || string(data) != "legacy-content" {
			t.Fatalf("restored legacy log content = %q, %v; want legacy-content", data, readErr)
		}
		if _, err := os.Lstat(preservedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preserved path %s after original rollback = %v, want os.ErrNotExist", preservedPath, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, ActiveLogMarkerName(base))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("active marker after original rollback = %v, want os.ErrNotExist", err)
		}
	})
}
