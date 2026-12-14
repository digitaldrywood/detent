package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/buildinfo"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	ghconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/instancelock"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

// This deadline only detects broken test synchronization and is deliberately
// generous enough for loaded hosted runners; timeout behavior uses controlled timers.
const doctorTestSafetyTimeout = 30 * time.Second

func TestCheckDoctorUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cfg        globalconfig.Update
		wantStatus doctorStatus
		wantDetail string
	}{
		{
			name:       "unset suggests automatic checks",
			wantStatus: doctorWarn,
			wantDetail: "update.auto_check_enabled",
		},
		{
			name: "enabled is healthy",
			cfg: globalconfig.Update{
				AutoCheckEnabled:   true,
				CheckIntervalHours: 12,
			},
			wantStatus: doctorOK,
			wantDetail: "enabled every 12 hours",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkDoctorUpdate(tt.cfg, nil)
			if got.Status != tt.wantStatus || !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("checkDoctorUpdate() = %#v, want status %s detail %q", got, tt.wantStatus, tt.wantDetail)
			}
		})
	}
}

func TestCheckDoctorUpdateRuntimeShowsHealthTimestamps(t *testing.T) {
	t.Parallel()

	lastCheck := time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC)
	nextCheck := lastCheck.Add(24 * time.Hour)
	port := 4101
	got := checkDoctorUpdateRuntime(context.Background(), globalconfig.Update{
		AutoCheckEnabled: true,
	}, BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{
		httpDo: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "http://127.0.0.1:4101/health" {
				t.Fatalf("request URL = %q", req.URL)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"update":{"enabled":true,"state":"scheduled","last_check_at":"` + lastCheck.Format(time.RFC3339) + `","last_applied_version":"1.2.4","next_check_at":"` + nextCheck.Format(time.RFC3339) + `"}}`)),
			}, nil
		},
	})
	for _, want := range []string{lastCheck.Format(time.RFC3339), "last applied version: 1.2.4", nextCheck.Format(time.RFC3339)} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail = %q, want %q", got.Detail, want)
		}
	}
}

func TestCheckDoctorBinary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		resolve    func(string, string) (string, error)
		runCommand func(context.Context, string, []string, string, ...string) error
		want       doctorStatus
		wantDetail string
	}{
		{
			name: "missing from path",
			resolve: func(string, string) (string, error) {
				return "", errors.New("missing")
			},
			runCommand: func(context.Context, string, []string, string, ...string) error {
				return nil
			},
			want:       doctorFail,
			wantDetail: "checked PATH:",
		},
		{
			name: "not runnable",
			resolve: func(string, string) (string, error) {
				return "/usr/bin/codex", nil
			},
			runCommand: func(context.Context, string, []string, string, ...string) error {
				return errors.New("permission denied")
			},
			want:       doctorFail,
			wantDetail: "permission denied",
		},
		{
			name: "runnable",
			resolve: func(string, string) (string, error) {
				return "/usr/bin/codex", nil
			},
			runCommand: func(context.Context, string, []string, string, ...string) error {
				return nil
			},
			want:       doctorOK,
			wantDetail: "is runnable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := checkDoctorBinary(context.Background(), doctorDeps{
				resolveCommandOnPath: tt.resolve,
				runCommandInDir:      tt.runCommand,
			}, doctorBinaryEnvironment{
				Source:         doctorBinaryPathSourceDoctor,
				CheckedPath:    "/doctor/bin",
				DoctorPath:     "/doctor/bin",
				FallbackReason: "orchestrator PATH is unavailable because no running instance was reachable",
			}, "codex", "codex binary", "--version", "install codex")
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s", got.Status, tt.want)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
		})
	}
}

func TestDoctorBinaryResolutionUsesSelectedEnvironment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		binary               string
		doctorPath           string
		orchestratorPath     string
		reachableErr         error
		wantSource           string
		wantCheckedPath      string
		wantDiffer           bool
		wantDetail           []string
		wantOrchestratorPath string
	}{
		{
			name:                 "agreeing environments use orchestrator",
			binary:               "codex",
			doctorPath:           "/shared/bin",
			orchestratorPath:     "/shared/bin",
			wantSource:           doctorBinaryPathSourceOrchestrator,
			wantCheckedPath:      "/shared/bin",
			wantDetail:           []string{"checked PATH: /shared/bin (orchestrator)"},
			wantOrchestratorPath: "/shared/bin",
		},
		{
			name:                 "binary present only in differing orchestrator environment",
			binary:               "claude",
			doctorPath:           "/doctor/bin",
			orchestratorPath:     "/orchestrator/bin",
			wantSource:           doctorBinaryPathSourceOrchestrator,
			wantCheckedPath:      "/orchestrator/bin",
			wantDiffer:           true,
			wantDetail:           []string{filepath.Join("/orchestrator/bin", "claude") + " is runnable", "doctor PATH: /doctor/bin", "doctor PATH differs from orchestrator PATH"},
			wantOrchestratorPath: "/orchestrator/bin",
		},
		{
			name:            "no reachable instance falls back to doctor",
			binary:          "git",
			doctorPath:      "/doctor/bin",
			reachableErr:    errors.New("connection refused"),
			wantSource:      doctorBinaryPathSourceDoctor,
			wantCheckedPath: "/doctor/bin",
			wantDetail:      []string{"checked PATH: /doctor/bin (doctor fallback)", "no running instance was reachable"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			deps := doctorDeps{
				lookupEnv: func(key string) string {
					if key != "PATH" {
						t.Fatalf("lookupEnv(%q), want PATH", key)
					}
					return tt.doctorPath
				},
				httpDo: func(*http.Request) (*http.Response, error) {
					if tt.reachableErr != nil {
						return nil, tt.reachableErr
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(
							`{"status":"ok","mode":"running","checks":{"hub":"configured","store":"configured","registry":"configured","connector":"configured"},"environment":{"path":"` + tt.orchestratorPath + `"}}`,
						)),
					}, nil
				},
				resolveCommandOnPath: func(pathValue string, binary string) (string, error) {
					if binary != tt.binary {
						t.Fatalf("binary = %q, want %q", binary, tt.binary)
					}
					if pathValue != tt.wantCheckedPath {
						t.Fatalf("pathValue = %q, want %q", pathValue, tt.wantCheckedPath)
					}
					return filepath.Join(tt.wantCheckedPath, binary), nil
				},
				runCommandInDir: func(_ context.Context, _ string, environment []string, _ string, _ ...string) error {
					wantEnvironment := []string{"PATH=" + tt.wantCheckedPath}
					if !slices.Equal(environment, wantEnvironment) {
						t.Fatalf("environment = %#v, want %#v", environment, wantEnvironment)
					}
					return nil
				},
			}
			port := 4100
			environment := resolveDoctorBinaryEnvironment(context.Background(), globalconfig.PathResolution{Path: "/config/global.yaml"}, BootConfig{Host: "127.0.0.1", Port: &port}, deps)
			check := checkDoctorBinary(context.Background(), deps, environment, tt.binary, tt.binary+" binary", "--version", "install "+tt.binary)

			if check.Status != doctorOK {
				t.Fatalf("Status = %s, want %s", check.Status, doctorOK)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(check.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", check.Detail, want)
				}
			}
			if check.BinaryResolution == nil {
				t.Fatal("BinaryResolution = nil")
			}
			if check.BinaryResolution.Source != tt.wantSource ||
				check.BinaryResolution.CheckedPath != tt.wantCheckedPath ||
				check.BinaryResolution.OrchestratorPath != tt.wantOrchestratorPath ||
				check.BinaryResolution.EnvironmentsDiffer != tt.wantDiffer {
				t.Fatalf("BinaryResolution = %#v", check.BinaryResolution)
			}

			raw, err := json.Marshal(check)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			var output struct {
				BinaryResolution doctorBinaryResolution `json:"binary_resolution"`
			}
			if err := json.Unmarshal(raw, &output); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if output.BinaryResolution.Source != tt.wantSource ||
				output.BinaryResolution.CheckedPath != tt.wantCheckedPath ||
				output.BinaryResolution.EnvironmentsDiffer != tt.wantDiffer {
				t.Fatalf("JSON binary_resolution = %#v", output.BinaryResolution)
			}
		})
	}
}

func TestDoctorLiveBootUsesConfiguredPortForZero(t *testing.T) {
	t.Parallel()

	configuredPort := 4100
	zero := 0
	explicit := 4200
	tests := []struct {
		name string
		boot BootConfig
		cfg  *globalconfig.Config
		want int
	}{
		{name: "explicit doctor port", boot: BootConfig{Port: &explicit}, cfg: &globalconfig.Config{Port: &configuredPort}, want: explicit},
		{name: "zero doctor port uses configured live port", boot: BootConfig{Port: &zero}, cfg: &globalconfig.Config{Port: &configuredPort}, want: configuredPort},
		{name: "zero doctor port uses default live port", boot: BootConfig{Port: &zero}, cfg: &globalconfig.Config{}, want: defaultWebPort},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := doctorLiveBoot(tt.boot, tt.cfg)
			if doctorServerPort(got) != tt.want {
				t.Fatalf("doctorServerPort() = %d, want %d", doctorServerPort(got), tt.want)
			}
		})
	}
}

func TestResolveDoctorCommandOnPath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	executable := "backend"
	mode := os.FileMode(0o755)
	if runtime.GOOS == "windows" {
		executable += ".exe"
		mode = 0o644
	}
	want := filepath.Join(root, executable)
	if err := os.WriteFile(want, []byte("example"), mode); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got, err := resolveDoctorCommandOnPath(root, executable)
	if err != nil {
		t.Fatalf("resolveDoctorCommandOnPath() error = %v", err)
	}
	if got != want {
		t.Fatalf("resolveDoctorCommandOnPath() = %q, want %q", got, want)
	}
}

func TestCheckDoctorInstanceIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		identity   globalconfig.Identity
		want       doctorStatus
		wantDetail string
	}{
		{
			name:       "omitted identity is valid",
			want:       doctorOK,
			wantDetail: "not configured",
		},
		{
			name: "configured identity",
			identity: globalconfig.Identity{
				Name:          "release-captain",
				GitHubLogin:   "detent-bot",
				OwnershipMode: "field",
				OwnerField:    "Owner",
			},
			want:       doctorOK,
			wantDetail: "release-captain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := checkDoctorInstanceIdentity(globalconfig.Config{
				Global: globalconfig.Settings{Identity: tt.identity},
			})
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s", got.Status, tt.want)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
		})
	}
}

func TestDoctorReportFailurePredicates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		report     doctorReport
		want       bool
		wantStrict bool
	}{
		{
			name: "ok checks pass",
			report: doctorReport{Checks: []doctorCheck{{
				Name:   "Config resolution",
				Status: doctorOK,
			}}},
		},
		{
			name: "warnings are advisory by default",
			report: doctorReport{Checks: []doctorCheck{{
				Name:   "Workflow optimization",
				Status: doctorWarn,
			}}},
			wantStrict: true,
		},
		{
			name: "workflow findings are advisory by default",
			report: doctorReport{
				WorkflowOptimization: doctorWorkflowOptimizationReport{
					Findings: []doctorWorkflowOptimizationFinding{{
						RuleID: "advisory",
					}},
				},
			},
			wantStrict: true,
		},
		{
			name: "fail checks fail by default",
			report: doctorReport{Checks: []doctorCheck{{
				Name:   "Hub connection",
				Status: doctorFail,
			}}},
			want:       true,
			wantStrict: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.report.HasFailures(); got != tt.want {
				t.Fatalf("HasFailures() = %v, want %v", got, tt.want)
			}
			if got := tt.report.HasStrictFailures(); got != tt.wantStrict {
				t.Fatalf("HasStrictFailures() = %v, want %v", got, tt.wantStrict)
			}
		})
	}
}

func TestCheckDoctorRuntimeSettingsReportsSources(t *testing.T) {
	t.Parallel()

	got := checkDoctorRuntimeSettings(RuntimeSettings{
		ConfigPath:  RuntimeValue{Value: "/tmp/global.yaml", Source: string(globalconfig.PathRuleFlag)},
		Env:         RuntimeValue{Value: "prod", Source: runtimeSourceDefault},
		LogLevel:    RuntimeValue{Value: "debug", Source: "LOG_LEVEL"},
		Port:        RuntimeIntValue{Value: 4000, Source: runtimeSourceConfig},
		GitHubToken: RuntimeSecret{Value: "secret-token", Source: "github_token", ResolvedVia: "gh"},
	})

	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s", got.Status, doctorOK)
	}
	for _, want := range []string{
		"config_path=/tmp/global.yaml (--config)",
		"env=prod (default)",
		"log_level=debug (LOG_LEVEL)",
		"port=4000 (config)",
		"github_token=resolved via gh",
	} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail missing %q:\n%s", want, got.Detail)
		}
	}
	if strings.Contains(got.Detail, "secret-token") {
		t.Fatalf("Detail leaked token: %s", got.Detail)
	}
}

func TestRunDoctorPreservesHintedRuntimeErrorHint(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	opts := successfulDoctorOptions(configPath)
	opts.read = func(string) (globalconfig.Config, error) {
		return globalconfig.Config{
			Path:       configPath,
			APIVersion: globalconfig.APIVersion,
			Kind:       globalconfig.Kind,
			Global: globalconfig.Settings{
				MaxConcurrentAgents: 1,
				Scheduling:          globalconfig.SchedulingWeighted,
			},
			Projects: []globalconfig.Project{
				{ID: "api", Workflow: "WORKFLOW.md", Workdir: "/repo"},
			},
		}, nil
	}
	deps := successfulDoctorDeps()
	deps.lookupEnv = func(string) string {
		return ""
	}
	deps.loadWorkflow = func(string) (workflowconfig.Workflow, error) {
		cfg := validDoctorWorkflow("/repo")
		cfg.Tracker.Kind = workflowconfig.TrackerGitHub
		return workflowconfig.Workflow{Config: cfg}, nil
	}

	report := runDoctor(context.Background(), doctorConfig{
		ConfigPath:   configPath,
		Host:         "127.0.0.1",
		Output:       io.Discard,
		CheckTimeout: time.Second,
	}, opts, deps)

	for _, check := range report.Checks {
		if check.Name != "Runtime settings" {
			continue
		}
		if check.Hint != githubAuthHint {
			t.Fatalf("Runtime settings hint = %q, want %q", check.Hint, githubAuthHint)
		}
		if strings.Contains(check.Detail, githubAuthHint) {
			t.Fatalf("Runtime settings detail includes hint: %q", check.Detail)
		}
		return
	}
	t.Fatal("Runtime settings check not found")
}

func TestCheckDoctorDetentExecutableReportsRunningBinary(t *testing.T) {
	t.Parallel()

	executablePath := filepath.Join("Users", "example-user", "go", "bin", "detent")
	got := checkDoctorDetentExecutable(buildinfo.Info{
		Version: "v1.2.3",
		Commit:  "abcdef123456",
		Date:    "2026-06-13T15:35:40Z",
	}, doctorDeps{
		executable: func() (string, error) {
			return executablePath, nil
		},
	})

	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s", got.Status, doctorOK)
	}
	for _, want := range []string{executablePath, "v1.2.3", "abcdef1"} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail missing %q:\n%s", want, got.Detail)
		}
	}
}

func TestCheckDoctorDetentServiceReportsRemoteBuild(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		version string
		commit  string
	}{
		{name: "release build", version: "v1.3.0", commit: "abcdef123456"},
		{name: "development build", version: "dev", commit: "123456abcdef"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			payload, err := json.Marshal(map[string]any{
				"status":  "ok",
				"version": tt.version,
				"commit":  tt.commit,
				"mode":    "running",
				"checks": map[string]string{
					"hub": "configured", "store": "configured", "registry": "configured", "connector": "configured",
				},
			})
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			port := 4017
			checks := checkDoctorDetentService(t.Context(), BootConfig{Host: "127.0.0.1", Port: &port}, buildinfo.Info{}, doctorDeps{
				httpDo: func(request *http.Request) (*http.Response, error) {
					if request.URL.String() != "http://127.0.0.1:4017/health" {
						t.Errorf("URL = %q, want configured health endpoint", request.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
				},
			})

			if len(checks) != 1 {
				t.Fatalf("checks = %#v, want one remote service check", checks)
			}
			got := checks[0]
			if got.Name != "Remote Detent service" || got.Status != doctorOK {
				t.Fatalf("check = %#v, want remote service OK", got)
			}
			for _, want := range []string{"remote service build", tt.version, tt.commit, "http://127.0.0.1:4017/health"} {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func TestCheckDoctorDetentServiceSkipsAbsentService(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{name: "connection refused", err: errors.New("connection refused")},
		{name: "request timeout", err: context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			checks := checkDoctorDetentService(t.Context(), BootConfig{}, buildinfo.Info{}, doctorDeps{
				httpDo: func(*http.Request) (*http.Response, error) {
					return nil, tt.err
				},
			})
			if len(checks) != 0 {
				t.Fatalf("checks = %#v, want absent service omitted", checks)
			}
		})
	}
}

func TestCheckDoctorDetentServiceReportsBuildDrift(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		running    buildinfo.Info
		installed  buildinfo.Info
		wantStatus doctorStatus
		wantDetail string
		wantHint   string
	}{
		{
			name:       "matching build",
			running:    buildinfo.Info{Version: "v1.2.3", Commit: "abcdef123456"},
			installed:  buildinfo.Info{Version: "v1.2.3", Commit: "abcdef123456"},
			wantStatus: doctorOK,
			wantDetail: "matches installed executable build",
		},
		{
			name:       "stale running build",
			running:    buildinfo.Info{Version: "v1.2.2", Commit: "123456abcdef"},
			installed:  buildinfo.Info{Version: "v1.2.3", Commit: "abcdef123456"},
			wantStatus: doctorWarn,
			wantDetail: "differs from installed executable build",
			wantHint:   "Restart the runner service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			payload, err := json.Marshal(map[string]any{
				"status":  "ok",
				"version": tt.running.Version,
				"commit":  tt.running.Commit,
				"mode":    "running",
				"checks": map[string]string{
					"hub": "configured", "store": "configured", "registry": "configured", "connector": "configured",
				},
			})
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			port := 4017
			checks := checkDoctorDetentService(t.Context(), BootConfig{Host: "127.0.0.1", Port: &port}, tt.installed, doctorDeps{
				httpDo: func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
				},
			})
			if len(checks) != 2 {
				t.Fatalf("checks = %#v, want remote service and build drift checks", checks)
			}
			got := checks[1]
			if got.Name != "Detent build drift" || got.Status != tt.wantStatus {
				t.Fatalf("check = %#v, want status %s", got, tt.wantStatus)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) || !strings.Contains(got.Hint, tt.wantHint) {
				t.Fatalf("check = %#v, want detail %q and hint %q", got, tt.wantDetail, tt.wantHint)
			}
		})
	}
}

func TestCheckDoctorInstanceLock(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	resolution := globalconfig.PathResolution{Path: filepath.Join(root, "global.yaml")}
	lockPath := filepath.Join(root, "detent.db.lock")

	check := checkDoctorInstanceLock(resolution)
	if check.Status != doctorOK || !strings.Contains(check.Detail, "no active or stale holder") {
		t.Fatalf("missing lock check = %+v, want OK", check)
	}

	if err := os.WriteFile(lockPath, []byte("pid=987654\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	check = checkDoctorInstanceLock(resolution)
	if check.Status != doctorWarn || !strings.Contains(check.Detail, "stale lock:") {
		t.Fatalf("stale lock check = %+v, want explicit stale warning", check)
	}

	lock, err := instancelock.Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	})
	check = checkDoctorInstanceLock(resolution)
	if check.Status != doctorOK || !strings.Contains(check.Detail, "is held by pid") {
		t.Fatalf("held lock check = %+v, want holder detail", check)
	}
}

func TestCheckDoctorServerPort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		listenErr  error
		closeErr   error
		want       doctorStatus
		wantDetail string
	}{
		{
			name:       "port unavailable",
			listenErr:  errors.New("address already in use"),
			want:       doctorFail,
			wantDetail: "address already in use",
		},
		{
			name:       "close fails after bind",
			closeErr:   errors.New("close failed"),
			want:       doctorWarn,
			wantDetail: "close failed",
		},
		{
			name:       "port available",
			want:       doctorOK,
			wantDetail: "available for pre-start bind",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			port := 0
			got := checkDoctorServerPort(context.Background(), BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{
				listen: func(_, address string) (net.Listener, error) {
					if address != "127.0.0.1:0" {
						t.Fatalf("listen address = %q, want 127.0.0.1:0", address)
					}
					if tt.listenErr != nil {
						return nil, tt.listenErr
					}
					return fakeDoctorListener{addr: fakeDoctorAddr("127.0.0.1:49152"), closeErr: tt.closeErr}, nil
				},
			})
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s", got.Status, tt.want)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
		})
	}
}

func TestCheckDoctorDashboardAddress(t *testing.T) {
	t.Parallel()

	configuredPort := 4000
	tests := []struct {
		name       string
		running    dashboardAddress
		wantStatus doctorStatus
		wantDetail string
	}{
		{
			name:       "matching config and running service",
			running:    dashboardAddress{Value: "127.0.0.1:4000", HostSource: dashboardAddressSourceServiceFlag, PortSource: dashboardAddressSourceServiceFlag},
			wantStatus: doctorOK,
			wantDetail: "matches the running Detent service",
		},
		{
			name:       "ephemeral doctor flag is not a running process mismatch",
			running:    dashboardAddress{Value: "127.0.0.1:0", HostSource: runtimeSourceDefault, PortSource: runtimeSourceFlag},
			wantStatus: doctorOK,
			wantDetail: "has no distinct running-process address override",
		},
		{
			name: "flag-only non-loopback bind mismatches config",
			running: dashboardAddress{
				Value:      "100.111.222.33:4000",
				HostSource: dashboardAddressSourceWorkerEnvironment,
				PortSource: dashboardAddressSourceWorkerEnvironment,
			},
			wantStatus: doctorFail,
			wantDetail: "config resolves the dashboard to 127.0.0.1:4000, but the running Detent service uses 100.111.222.33:4000 (from worker environment)",
		},
	}
	ephemeralPort := 0
	ephemeralTests := []struct {
		name       string
		running    dashboardAddress
		wantStatus doctorStatus
		wantDetail string
	}{
		{
			name:       "port 0 accepts the running listener's port",
			running:    dashboardAddress{Value: "127.0.0.1:50036", HostSource: dashboardAddressSourceListener, PortSource: dashboardAddressSourceListener},
			wantStatus: doctorOK,
			wantDetail: "matches the running Detent service",
		},
		{
			name:       "port 0 still requires the configured host",
			running:    dashboardAddress{Value: "100.111.222.33:50036", HostSource: dashboardAddressSourceListener, PortSource: dashboardAddressSourceListener},
			wantStatus: doctorFail,
			wantDetail: "config resolves the dashboard to 127.0.0.1:0",
		},
	}
	for _, tt := range ephemeralTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := checkDoctorDashboardAddress(BootConfig{Port: &ephemeralPort}, tt.running)
			if got.Status != tt.wantStatus || !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("checkDoctorDashboardAddress() = %#v, want status %s detail containing %q", got, tt.wantStatus, tt.wantDetail)
			}
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := checkDoctorDashboardAddress(BootConfig{Port: &configuredPort}, tt.running)
			if got.Status != tt.wantStatus || !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("checkDoctorDashboardAddress() = %#v, want status %s detail containing %q", got, tt.wantStatus, tt.wantDetail)
			}
		})
	}
}

func TestCheckDoctorServerPortProbesExistingInstance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		host       string
		statusCode int
		body       string
		want       doctorStatus
		wantDetail []string
	}{
		{
			name:       "healthy running detent on wildcard host",
			host:       "0.0.0.0",
			statusCode: http.StatusOK,
			body:       `{"status":"ok","mode":"running","checks":{"hub":"configured","store":"configured","registry":"configured","connector":"configured"},"budgets":[{"project_id":"detent","enabled":true,"per_day_max_usd":250,"per_issue_max_usd":25}]}`,
			want:       doctorOK,
			wantDetail: []string{
				"running Detent instance",
				"http://127.0.0.1:",
				"/health",
				"status ok",
				"mode running",
				"enforced budget: detent enabled=true per_day_max_usd=250.00 per_issue_max_usd=25.00",
			},
		},
		{
			name:       "unhealthy detent service",
			host:       "127.0.0.1",
			statusCode: http.StatusOK,
			body:       `{"status":"error","mode":"running","checks":{"hub":"configured","store":"configured","registry":"configured","connector":"configured"}}`,
			want:       doctorOK,
			wantDetail: []string{
				"running Detent instance",
				"status error",
			},
		},
		{
			name:       "non-detent service",
			host:       "127.0.0.1",
			statusCode: http.StatusOK,
			body:       `{"status":"ok"}`,
			want:       doctorFail,
			wantDetail: []string{
				"pre-start bind",
				"health probe",
				"did not return Detent health",
			},
		},
		{
			name:       "generic health service",
			host:       "127.0.0.1",
			statusCode: http.StatusOK,
			body:       `{"status":"ok","mode":"ready","checks":{}}`,
			want:       doctorFail,
			wantDetail: []string{
				"pre-start bind",
				"health probe",
				"did not return Detent health",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			port := occupiedDoctorPort(t, doctorHealthProbeHost(tt.host), tt.statusCode, tt.body)
			probeAddr := net.JoinHostPort(doctorHealthProbeHost(tt.host), strconv.Itoa(port))
			var listenConfig net.ListenConfig
			shadow, err := listenConfig.Listen(t.Context(), "tcp", probeAddr)
			if err == nil {
				if closeErr := shadow.Close(); closeErr != nil {
					t.Errorf("Close() shadow listener error = %v", closeErr)
				}
				t.Fatalf("health fixture does not reserve probe address %s", probeAddr)
			}
			if !doctorListenErrIndicatesOccupied(err) {
				t.Fatalf("Listen(%q) error = %v, want occupied address", probeAddr, err)
			}
			got := checkDoctorServerPort(context.Background(), BootConfig{Host: tt.host, Port: &port}, doctorDeps{
				listen: func(network, address string) (net.Listener, error) {
					wantAddr := net.JoinHostPort(tt.host, strconv.Itoa(port))
					if network != "tcp" || address != wantAddr {
						t.Fatalf("listen(%q, %q), want tcp, %q", network, address, wantAddr)
					}
					return listenConfig.Listen(t.Context(), network, probeAddr)
				},
			})
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s: %+v", got.Status, tt.want, got)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func TestCheckDoctorServerPortRejectsHealthProbeEOF(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		handler    http.HandlerFunc
		wantDetail string
	}{
		{
			name: "connection closes before response",
			handler: func(http.ResponseWriter, *http.Request) {
				panic(http.ErrAbortHandler)
			},
			wantDetail: "could not be reached",
		},
		{
			name: "incomplete health response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				if _, err := io.WriteString(w, `{"status":`); err != nil {
					t.Errorf("WriteString() error = %v", err)
				}
			},
			wantDetail: "did not return Detent health",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(tt.handler)
			t.Cleanup(server.Close)
			port := doctorPortFromAddr(t, server.Listener.Addr())
			got := checkDoctorServerPort(t.Context(), BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{})
			if got.Status != doctorFail {
				t.Fatalf("Status = %s, want %s: %+v", got.Status, doctorFail, got)
			}
			for _, want := range []string{tt.wantDetail, "EOF"} {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func TestDoctorHealthProbeHostMapsWildcardToLoopback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		want string
	}{
		{name: "empty uses default", want: "127.0.0.1"},
		{name: "ipv4 wildcard", host: "0.0.0.0", want: "127.0.0.1"},
		{name: "ipv6 wildcard", host: "::", want: "::1"},
		{name: "bracketed ipv6 wildcard", host: "[::]", want: "::1"},
		{name: "loopback unchanged", host: "127.0.0.1", want: "127.0.0.1"},
		{name: "hostname unchanged", host: "dashboard.internal", want: "dashboard.internal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := doctorHealthProbeHost(tt.host); got != tt.want {
				t.Fatalf("doctorHealthProbeHost(%q) = %q, want %q", tt.host, got, tt.want)
			}
		})
	}
}

func TestServerAddrNormalizesBracketedIPv6Host(t *testing.T) {
	t.Parallel()

	port := 4001
	if got := serverAddr(BootConfig{Host: "[::]", Port: &port}); got != "[::]:4001" {
		t.Fatalf("serverAddr() = %q, want [::]:4001", got)
	}
}

func TestDoctorListenErrIndicatesOccupied(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", want: false},
		{name: "unix bind collision", err: errors.New("bind: address already in use"), want: true},
		{name: "windows bind collision", err: errors.New("bind: Only one usage of each socket address (protocol/network address/port) is normally permitted."), want: true},
		{name: "other listen error", err: errors.New("bind: permission denied"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := doctorListenErrIndicatesOccupied(tt.err); got != tt.want {
				t.Fatalf("doctorListenErrIndicatesOccupied() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDoctorCommandExitStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		deps       doctorDeps
		wantErr    error
		wantOutput string
	}{
		{
			name:       "passes with warnings only",
			deps:       successfulDoctorDeps(),
			wantOutput: "Result: PASS",
		},
		{
			name:       "strict fails with warnings only",
			args:       []string{"--strict"},
			deps:       successfulDoctorDeps(),
			wantErr:    ErrDoctorFailed,
			wantOutput: "Result: FAIL",
		},
		{
			name: "fails when any check fails",
			deps: doctorDeps{
				runCommandInDir: func(_ context.Context, _ string, _ []string, path string, _ ...string) error {
					if strings.HasSuffix(path, "codex") {
						return errors.New("not runnable")
					}
					return nil
				},
			},
			wantErr:    ErrDoctorFailed,
			wantOutput: "Result: FAIL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			configPath := filepath.Join(t.TempDir(), "global.yaml")
			env := ""
			logLevel := ""
			host := "127.0.0.1"
			port := 0
			opts := successfulDoctorOptions(configPath)
			deps := successfulDoctorDeps()
			if tt.deps.runCommandInDir != nil {
				deps.runCommandInDir = tt.deps.runCommandInDir
			}
			cmd := newDoctorCommandWithDeps(&configPath, &env, &logLevel, &host, &port, opts, deps)
			cmd.SetArgs(tt.args)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&bytes.Buffer{})

			err := cmd.Execute()
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Execute() error = %v, want %v", err, tt.wantErr)
			}
			if !strings.Contains(stdout.String(), tt.wantOutput) {
				t.Fatalf("output missing %q:\n%s", tt.wantOutput, stdout.String())
			}
		})
	}
}

func TestDoctorCommandStreamsProgressBeforeSlowCheckCompletes(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	env := ""
	logLevel := ""
	host := "127.0.0.1"
	port := 0
	opts := successfulDoctorOptions(configPath)
	deps := successfulDoctorDeps()
	codexStarted := make(chan struct{})
	releaseCodex := make(chan struct{})
	var once sync.Once
	deps.runCommandInDir = func(ctx context.Context, _ string, _ []string, path string, _ ...string) error {
		if strings.HasSuffix(path, "codex") {
			once.Do(func() {
				close(codexStarted)
			})
			select {
			case <-releaseCodex:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	cmd := newDoctorCommandWithDeps(&configPath, &env, &logLevel, &host, &port, opts, deps)
	stdout := &synchronizedBuffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(&bytes.Buffer{})

	errs := make(chan error, 1)
	go func() {
		errs <- cmd.Execute()
	}()

	select {
	case <-codexStarted:
	case <-time.After(doctorTestSafetyTimeout):
		t.Fatal("codex check did not start")
	}
	if got := stdout.String(); !strings.Contains(got, "RUN    codex binary") {
		t.Fatalf("progress output missing codex start before check returned:\n%s", got)
	}
	close(releaseCodex)

	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("Execute() error = %v, want nil", err)
		}
	case <-time.After(doctorTestSafetyTimeout):
		t.Fatal("timed out waiting for doctor command")
	}
}

func TestDoctorCommandTimeoutFlagBoundsCheck(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	env := ""
	logLevel := ""
	host := "127.0.0.1"
	port := 0
	opts := successfulDoctorOptions(configPath)
	deps := successfulDoctorDeps()
	releaseCodex := make(chan struct{})
	defer close(releaseCodex)
	deps.runCommandInDir = func(_ context.Context, _ string, _ []string, path string, _ ...string) error {
		if strings.HasSuffix(path, "codex") {
			<-releaseCodex
		}
		return nil
	}

	cmd := newDoctorCommandWithDeps(&configPath, &env, &logLevel, &host, &port, opts, deps)
	cmd.SetArgs([]string{"--timeout", "20ms"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if !errors.Is(err, ErrDoctorFailed) {
		t.Fatalf("Execute() error = %v, want %v", err, ErrDoctorFailed)
	}
	for _, want := range []string{"FAIL", "codex binary", "timed out after 20ms", "Result: FAIL"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestDoctorCommandWritesJSONReport(t *testing.T) {
	t.Setenv("DETENT_FORMAT", "json")

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	env := ""
	logLevel := ""
	host := "127.0.0.1"
	port := 0
	opts := successfulDoctorOptions(configPath)
	deps := successfulDoctorDeps()

	cmd := newDoctorCommandWithDeps(&configPath, &env, &logLevel, &host, &port, opts, deps)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var got struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
			Hint   string `json:"hint,omitempty"`
		} `json:"checks"`
		Summary struct {
			OK   int `json:"ok"`
			Warn int `json:"warn"`
			Fail int `json:"fail"`
		} `json:"summary"`
		Result string `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal() error = %v\n%s", err, stdout.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		t.Fatalf("Unmarshal() raw error = %v\n%s", err, stdout.String())
	}
	if _, ok := raw["scope"]; ok {
		t.Fatalf("host-wide JSON includes scope, want scope omitted:\n%s", stdout.String())
	}
	if got.Result != "PASS" {
		t.Fatalf("result = %q, want PASS", got.Result)
	}
	if got.Summary.OK == 0 {
		t.Fatalf("summary.ok = 0, want successful checks\n%s", stdout.String())
	}
	if len(got.Checks) == 0 {
		t.Fatal("checks length = 0, want checks")
	}
	if strings.Contains(stdout.String(), "RUN    ") {
		t.Fatalf("json stdout contains progress lines:\n%s", stdout.String())
	}
}

func TestRunDoctorChecksRunsJobsInParallel(t *testing.T) {
	t.Parallel()

	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	jobs := []doctorCheckJob{
		{
			Name: "first",
			Run: func(context.Context) []doctorCheck {
				close(firstStarted)
				<-secondStarted
				return []doctorCheck{{Name: "first", Status: doctorOK, Detail: "done"}}
			},
		},
		{
			Name: "second",
			Run: func(context.Context) []doctorCheck {
				close(secondStarted)
				<-firstStarted
				return []doctorCheck{{Name: "second", Status: doctorOK, Detail: "done"}}
			},
		},
	}

	results := runDoctorChecks(context.Background(), jobs, time.Second, io.Discard)
	if len(results) != 2 || len(results[0]) != 1 || len(results[1]) != 1 {
		t.Fatalf("results = %#v", results)
	}
	if results[0][0].Name != "first" || results[1][0].Name != "second" {
		t.Fatalf("results order = %#v, want first then second", results)
	}
}

func TestParallelDoctorValidationDoesNotMutateCachedWorkflow(t *testing.T) {
	t.Parallel()

	const laneCount = 10_000
	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = ""
	cfg.Observability.Staleness.Lanes = make([]workflowconfig.StalenessLaneThreshold, laneCount)
	for index := range cfg.Observability.Staleness.Lanes {
		cfg.Observability.Staleness.Lanes[index] = workflowconfig.StalenessLaneThreshold{
			State:          " Lane " + strconv.Itoa(index) + " ",
			ThresholdHours: 1,
		}
	}
	wantLanes := slices.Clone(cfg.Observability.Staleness.Lanes)
	workflow := workflowconfig.Workflow{Config: cfg}
	project := globalconfig.Project{ID: "detent", Workflow: "WORKFLOW.md", Workdir: "/repo"}
	deps := doctorDeps{
		loadWorkflow: func(string) (workflowconfig.Workflow, error) {
			return workflow, nil
		},
		workflowCache: newDoctorWorkflowCache(),
	}
	if _, err := loadDoctorProjectWorkflow(context.Background(), project, deps); err != nil {
		t.Fatalf("loadDoctorProjectWorkflow() error = %v", err)
	}

	jobs := []doctorCheckJob{
		{
			Name: "Project detent checks",
			Run: func(ctx context.Context) []doctorCheck {
				return checkDoctorProject(ctx, project, deps, RuntimeSecret{}, false)
			},
		},
		{
			Name: "Project detent checks again",
			Run: func(ctx context.Context) []doctorCheck {
				return checkDoctorProject(ctx, project, deps, RuntimeSecret{}, false)
			},
		},
	}

	results := runDoctorChecks(context.Background(), jobs, doctorTestSafetyTimeout, io.Discard)
	if len(results) != len(jobs) {
		t.Fatalf("results len = %d, want %d", len(results), len(jobs))
	}
	if !slices.Equal(cfg.Observability.Staleness.Lanes, wantLanes) {
		t.Fatal("parallel doctor validation mutated cached workflow staleness lanes")
	}
}

func TestDoctorReportKeepsStableOrderAfterParallelChecks(t *testing.T) {
	t.Parallel()

	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	jobs := []doctorCheckJob{
		{
			Name: "first",
			Run: func(context.Context) []doctorCheck {
				<-secondDone
				close(firstDone)
				return []doctorCheck{{Name: "first", Status: doctorOK, Detail: "done"}}
			},
		},
		{
			Name: "second",
			Run: func(context.Context) []doctorCheck {
				close(secondDone)
				return []doctorCheck{{Name: "second", Status: doctorOK, Detail: "done"}}
			},
		},
	}

	var report doctorReport
	for _, checks := range runDoctorChecks(context.Background(), jobs, time.Second, io.Discard) {
		report.Checks = append(report.Checks, checks...)
	}
	select {
	case <-firstDone:
	default:
		t.Fatal("first check did not complete")
	}

	var output bytes.Buffer
	if err := writeDoctorReport(&output, report); err != nil {
		t.Fatalf("writeDoctorReport() error = %v", err)
	}
	got := output.String()
	firstIndex := strings.Index(got, "first")
	secondIndex := strings.Index(got, "second")
	if firstIndex < 0 || secondIndex < 0 || firstIndex > secondIndex {
		t.Fatalf("report order =\n%s\nwant first before second", got)
	}
}

func TestRunDoctorCheckTimesOutUnresponsiveJob(t *testing.T) {
	t.Parallel()

	timer := &controlledDoctorCheckTimer{deadline: make(chan time.Time)}
	checksDone := make(chan []doctorCheck, 1)
	go func() {
		checksDone <- runDoctorCheckWithTimer(context.Background(), doctorCheckJob{
			Name: "slow check",
			Run: func(context.Context) []doctorCheck {
				select {}
			},
		}, 20*time.Millisecond, timer)
	}()
	timer.Expire()
	checks := <-checksDone

	if len(checks) != 1 {
		t.Fatalf("checks len = %d, want 1", len(checks))
	}
	if checks[0].Status != doctorFail {
		t.Fatalf("Status = %s, want %s", checks[0].Status, doctorFail)
	}
	if checks[0].Name != "slow check" || !strings.Contains(checks[0].Detail, "timed out after 20ms") {
		t.Fatalf("check = %#v, want timeout detail", checks[0])
	}
	if !strings.Contains(checks[0].Hint, "detent doctor --timeout 30s --port 0") {
		t.Fatalf("Hint = %q, want retry command", checks[0].Hint)
	}
}

func TestRunDoctorCheckTimeoutReportsCurrentInnerCheck(t *testing.T) {
	t.Parallel()

	timer := &controlledDoctorCheckTimer{deadline: make(chan time.Time)}
	checksDone := make(chan []doctorCheck, 1)
	go func() {
		checksDone <- runDoctorCheckWithTimer(context.Background(), doctorCheckJob{
			Name:    "Project alpha checks",
			Current: func() string { return "Project alpha GitHub readiness" },
			Run: func(context.Context) []doctorCheck {
				select {}
			},
		}, 20*time.Millisecond, timer)
	}()
	timer.Expire()
	checks := <-checksDone

	if len(checks) != 1 {
		t.Fatalf("checks len = %d, want 1", len(checks))
	}
	for _, want := range []string{"timed out after 20ms", "Project alpha GitHub readiness"} {
		if !strings.Contains(checks[0].Detail, want) {
			t.Fatalf("Detail = %q, want containing %q", checks[0].Detail, want)
		}
	}
}

func TestRunDoctorCheckRenewsTimeoutForReportedProgress(t *testing.T) {
	t.Parallel()

	const timeout = 100 * time.Millisecond
	progress := newDoctorCheckProgress()
	timer := &controlledDoctorCheckTimer{
		deadline: make(chan time.Time),
		resets:   make(chan time.Duration),
	}
	advance := make(chan struct{})
	checksDone := make(chan []doctorCheck, 1)
	stuck := time.NewTimer(doctorTestSafetyTimeout)
	defer stuck.Stop()
	go func() {
		checksDone <- runDoctorCheckWithTimer(context.Background(), doctorCheckJob{
			Name:     "Project alpha checks",
			Current:  progress.Current,
			Progress: progress.Updates(),
			Run: func(ctx context.Context) []doctorCheck {
				for _, name := range []string{"first", "second", "third"} {
					progress.Set("Project alpha "+name, nil)
					select {
					case <-ctx.Done():
						return nil
					case <-advance:
					}
				}
				return []doctorCheck{{Name: "Project alpha checks", Status: doctorOK, Detail: "done"}}
			},
		}, timeout, timer)
	}()

	for range 3 {
		select {
		case got := <-timer.resets:
			if got != timeout {
				t.Fatalf("timer reset = %s, want %s", got, timeout)
			}
		case <-stuck.C:
			t.Fatal("timed out waiting for timer reset")
		}
		advance <- struct{}{}
	}

	var checks []doctorCheck
	select {
	case checks = <-checksDone:
	case <-stuck.C:
		t.Fatal("timed out waiting for completed project checks")
	}
	if len(checks) != 1 || checks[0].Status != doctorOK {
		t.Fatalf("checks = %#v, want completed project checks", checks)
	}
}

type controlledDoctorCheckTimer struct {
	deadline chan time.Time
	resets   chan time.Duration
}

func (t *controlledDoctorCheckTimer) C() <-chan time.Time {
	return t.deadline
}

func (t *controlledDoctorCheckTimer) Reset(timeout time.Duration) bool {
	if t.resets != nil {
		t.resets <- timeout
	}
	return true
}

func (t *controlledDoctorCheckTimer) Stop() bool {
	return true
}

func (t *controlledDoctorCheckTimer) Expire() {
	t.deadline <- time.Time{}
}

func TestRunDoctorCheckFreezesProgressBeforeCancellation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		timeout      time.Duration
		cancelParent bool
		wantErr      error
	}{
		{
			name:    "timer expiration",
			timeout: 20 * time.Millisecond,
			wantErr: context.DeadlineExceeded,
		},
		{
			name:         "parent cancellation",
			timeout:      time.Second,
			cancelParent: true,
			wantErr:      context.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			progress := newDoctorCheckProgress()
			postCancelPublication := make(chan struct{})
			workerContext := make(chan context.Context, 1)
			workerStarted := make(chan struct{})
			parentCtx, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			timer := &controlledDoctorCheckTimer{deadline: make(chan time.Time)}
			if tt.cancelParent {
				go func() {
					<-workerStarted
					cancelParent()
				}()
			} else {
				go func() {
					<-workerStarted
					timer.Expire()
				}()
			}

			var freezeSawCanceledWorker bool
			completed := doctorCheck{Name: "Project alpha workflow", Status: doctorOK, Detail: "loaded"}
			canceled := doctorCheck{Name: "Project alpha route models", Status: doctorFail, Detail: "context canceled"}
			checks := runDoctorCheckWithTimer(parentCtx, doctorCheckJob{
				Name: "Project alpha checks",
				Freeze: func() doctorCheckSnapshot {
					ctx := <-workerContext
					select {
					case <-ctx.Done():
						freezeSawCanceledWorker = true
					default:
					}
					return progress.Freeze()
				},
				Progress: progress.Updates(),
				Run: func(ctx context.Context) []doctorCheck {
					workerContext <- ctx
					progress.Set("Project alpha route models", []doctorCheck{completed})
					close(workerStarted)
					<-ctx.Done()
					progress.Set("Project alpha GitHub readiness", []doctorCheck{completed, canceled})
					close(postCancelPublication)
					return []doctorCheck{completed, canceled}
				},
			}, tt.timeout, timer)

			if freezeSawCanceledWorker {
				t.Fatal("worker context was canceled before progress was frozen")
			}
			select {
			case <-postCancelPublication:
			case <-time.After(doctorTestSafetyTimeout):
				t.Fatal("job did not attempt to publish after cancellation")
			}
			postPublicationSnapshot := progress.Freeze()
			if postPublicationSnapshot.Current != "Project alpha route models" {
				t.Fatalf("current stage after rejected publication = %q, want %q", postPublicationSnapshot.Current, "Project alpha route models")
			}
			if len(postPublicationSnapshot.Checks) != 1 ||
				postPublicationSnapshot.Checks[0].Name != completed.Name ||
				postPublicationSnapshot.Checks[0].Status != completed.Status ||
				postPublicationSnapshot.Checks[0].Detail != completed.Detail {
				t.Fatalf("checks after rejected publication = %#v, want [%#v]", postPublicationSnapshot.Checks, completed)
			}
			if len(checks) != 2 {
				t.Fatalf("checks = %#v, want frozen completed check followed by failure", checks)
			}
			if checks[0].Name != completed.Name || checks[0].Status != completed.Status || checks[0].Detail != completed.Detail {
				t.Fatalf("checks[0] = %#v, want %#v", checks[0], completed)
			}
			if checks[1].Name != "Project alpha checks" || !strings.Contains(checks[1].Detail, "while running Project alpha route models") {
				t.Fatalf("failure check = %#v, want frozen route-model stage", checks[1])
			}
			if !strings.Contains(checks[1].Detail, tt.wantErr.Error()) {
				t.Fatalf("failure detail = %q, want parent error %q", checks[1].Detail, tt.wantErr)
			}
		})
	}
}

func TestDoctorNormalizedTimeoutDefaultsToLiveReadinessBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "zero uses default", want: 30 * time.Second},
		{name: "negative uses default", timeout: -time.Second, want: 30 * time.Second},
		{name: "positive is preserved", timeout: 250 * time.Millisecond, want: 250 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := doctorNormalizedTimeout(tt.timeout); got != tt.want {
				t.Fatalf("doctorNormalizedTimeout(%s) = %s, want %s", tt.timeout, got, tt.want)
			}
		})
	}
}

func validDoctorWorkflow(sourceRoot string) workflowconfig.Config {
	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	cfg.Workspace.Root = sourceRoot
	cfg.Budget.BillingMode = workflowconfig.BillingModeMetered
	cfg.Budget.Enabled = true
	return cfg
}

func validDoctorWorkflowWithBackends(sourceRoot string, backends ...workflowconfig.AgentBackend) workflowconfig.Config {
	cfg := validDoctorWorkflow(sourceRoot)
	cfg.Agents.Backends = append([]workflowconfig.AgentBackend{}, backends...)
	return cfg
}

func doctorCodexAgentBackend(id string) workflowconfig.AgentBackend {
	return workflowconfig.AgentBackend{
		ID:       id,
		Kind:     workflowconfig.AgentBackendCodex,
		Protocol: "app-server",
		Command:  "codex",
	}
}

func doctorClaudeCodeAgentBackend(id string) workflowconfig.AgentBackend {
	return workflowconfig.AgentBackend{
		ID:       id,
		Kind:     workflowconfig.AgentBackendClaudeCode,
		Protocol: "headless",
		Command:  "claude",
	}
}

func validDoctorGlobalWithProjects(configPath string, ids ...string) globalconfig.Config {
	projects := make([]globalconfig.Project, 0, len(ids))
	for _, id := range ids {
		projects = append(projects, globalconfig.Project{
			ID:       id,
			Workflow: id + "/WORKFLOW.md",
			Workdir:  "/" + id,
			Weight:   1,
		})
	}
	return globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: projects,
	}
}

func validDoctorAutoPromoteWorkflow() workflowconfig.Config {
	cfg := validDoctorWorkflow("/repo")
	cfg.Gate.SecurityAudit.Enabled = false
	cfg.Tracker.Kind = workflowconfig.TrackerGitHub
	cfg.Tracker.APIKey = "token"
	cfg.Tracker.ProjectSlug = "PVT_1"
	cfg.Tracker.ActiveStates = []string{"Todo", "In Progress", "Rework", "Merging"}
	cfg.Tracker.ObservedStates = []string{"Backlog", "Human Review", "Blocked"}
	cfg.Agent.AutoPromote.Enabled = true
	cfg.Agent.AutoPromote.QuietSeconds = 600
	return cfg
}

func validDoctorDependencyWorkflow(enabled bool) workflowconfig.Config {
	cfg := validDoctorWorkflow("/repo")
	cfg.Tracker.Kind = workflowconfig.TrackerGitHub
	cfg.Tracker.APIKey = "token"
	cfg.Tracker.ProjectSlug = "PVT_1"
	cfg.Tracker.DependencyAutoUnblock.Enabled = enabled
	cfg.Tracker.DependencyAutoUnblock.SourceStates = []string{"Blocked"}
	cfg.Tracker.DependencyAutoUnblock.TargetState = "Todo"
	cfg.Tracker.DependencyAutoUnblock.Readiness = workflowconfig.DependencyReadinessTerminalOrMerged
	cfg.Tracker.ActiveStates = []string{"Todo", "In Progress", "Rework"}
	return cfg
}

func doctorAutoPromoteIssue(id string, pullRequest *connector.PullRequest) connector.Issue {
	issue := connector.NewIssue()
	issue.ID = id
	issue.Identifier = "digitaldrywood/detent#399"
	issue.Title = "Auto promote diagnostic"
	issue.State = "Human Review"
	issue.PullRequest = pullRequest
	return issue
}

func doctorDependencyIssue(id string, blockedBy []connector.BlockedRef) connector.Issue {
	issue := connector.NewIssue()
	issue.ID = id
	issue.Identifier = "digitaldrywood/detent#" + strings.TrimPrefix(id, "issue-")
	issue.Title = "Dependency diagnostic"
	issue.State = "Blocked"
	issue.BlockedBy = blockedBy
	return issue
}

func doctorDependencyIssueWithBody(id string, body string) connector.Issue {
	issue := doctorDependencyIssue(id, nil)
	issue.Description = body
	return issue
}

func doctorDependencyResolvedIssue(id string, identifier string, state string, closed bool, pullRequest *connector.PullRequest) connector.Issue {
	issue := connector.NewIssue()
	issue.ID = id
	issue.Identifier = identifier
	issue.Title = "Dependency blocker"
	issue.State = state
	issue.Closed = closed
	issue.PullRequest = pullRequest
	return issue
}

type fakeDoctorAutoPromoteConnector struct {
	issues                   []connector.Issue
	mergedIssues             []connector.Issue
	hydratedIssues           []connector.Issue
	resolvedIssues           []connector.Issue
	capabilities             []connector.DependencyCapability
	drift                    connector.StatusDrift
	driftErr                 error
	verifyErr                error
	verifyStates             []string
	limit                    int
	scan                     *connector.IssueStateScan
	fetchIssuesByStatesLimit func(context.Context, []string, int) ([]connector.Issue, error)
}

func (c *fakeDoctorAutoPromoteConnector) FetchIssuesByStates(_ context.Context, states []string) ([]connector.Issue, error) {
	return c.issuesForStates(states), nil
}

func (c *fakeDoctorAutoPromoteConnector) FetchIssuesByStatesLimit(ctx context.Context, states []string, limit int) ([]connector.Issue, error) {
	c.limit = limit
	if c.fetchIssuesByStatesLimit != nil {
		return c.fetchIssuesByStatesLimit(ctx, states, limit)
	}
	return c.issuesForStates(states), nil
}

func (c *fakeDoctorAutoPromoteConnector) FetchIssuesByStatesScan(_ context.Context, states []string, limit int) (connector.IssueStateScan, error) {
	c.limit = limit
	if c.scan != nil && !doctorFakeTerminalStates(states) {
		return *c.scan, nil
	}
	scan := doctorIssueStateScan(c.issuesForStates(states))
	if limit > 0 && len(scan.Issues) > limit {
		scan.Issues = scan.Issues[:limit]
	}
	return scan, nil
}

func (c *fakeDoctorAutoPromoteConnector) issuesForStates(states []string) []connector.Issue {
	if doctorFakeTerminalStates(states) {
		return c.mergedIssues
	}
	return c.issues
}

func doctorFakeTerminalStates(states []string) bool {
	for _, state := range states {
		switch strings.ToLower(strings.TrimSpace(state)) {
		case "done", "cancelled", "canceled":
			return true
		}
	}
	return false
}

func (c *fakeDoctorAutoPromoteConnector) FetchIssueStatesByIdentifiers(_ context.Context, identifiers []string) ([]connector.Issue, error) {
	wanted := make(map[string]struct{}, len(identifiers))
	for _, identifier := range identifiers {
		wanted[strings.ToLower(strings.TrimSpace(identifier))] = struct{}{}
	}
	issues := make([]connector.Issue, 0, len(c.hydratedIssues)+len(c.resolvedIssues))
	for _, issue := range append(c.hydratedIssues, c.resolvedIssues...) {
		if _, ok := wanted[strings.ToLower(strings.TrimSpace(issue.Identifier))]; ok {
			issues = append(issues, issue)
		}
	}
	return issues, nil
}

func (c *fakeDoctorAutoPromoteConnector) VerifyStatusOptions(_ context.Context, states []string) error {
	c.verifyStates = append([]string(nil), states...)
	return c.verifyErr
}

func (c *fakeDoctorAutoPromoteConnector) FetchStatusDrift(context.Context) (connector.StatusDrift, error) {
	return c.drift, c.driftErr
}

func (c *fakeDoctorAutoPromoteConnector) DependencyCapabilities() []connector.DependencyCapability {
	return append([]connector.DependencyCapability(nil), c.capabilities...)
}

func stringSliceContains(values []string, want string) bool {
	return slices.Contains(values, want)
}

func successfulDoctorOptions(configPath string) options {
	return successfulDoctorOptionsWithConfig(configPath, globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{},
	})
}

func successfulDoctorOptionsWithConfig(configPath string, cfg globalconfig.Config) options {
	return options{
		resolvePath: func(string) (globalconfig.PathResolution, error) {
			return globalconfig.PathResolution{Path: configPath, Rule: globalconfig.PathRuleFlag}, nil
		},
		read: func(string) (globalconfig.Config, error) {
			cfg.Path = configPath
			return cfg, nil
		},
		readProject: func(_ string, projectID string) (globalconfig.Config, []string, error) {
			scoped, scope, _ := scopeDoctorGlobalConfig(cfg, projectID)
			scoped.Path = configPath
			return scoped, scope.SkippedProjects, nil
		},
		stdoutTTY: func() bool { return true },
	}
}

func assertDoctorCheck(t *testing.T, report doctorReport, name string, status doctorStatus, detail string) {
	t.Helper()

	for _, check := range report.Checks {
		if check.Name != name {
			continue
		}
		if check.Status != status {
			t.Fatalf("%s status = %s, want %s", name, check.Status, status)
		}
		if !strings.Contains(check.Detail, detail) && !strings.Contains(check.Hint, detail) {
			t.Fatalf("%s missing %q:\nDetail: %s\nHint: %s", name, detail, check.Detail, check.Hint)
		}
		return
	}
	t.Fatalf("missing doctor check %q in %#v", name, report.Checks)
}

func doctorCheckByName(t *testing.T, report doctorReport, name string) doctorCheck {
	t.Helper()

	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("missing doctor check %q in %#v", name, report.Checks)
	return doctorCheck{}
}

func assertDoctorMissingCheck(t *testing.T, report doctorReport, name string) {
	t.Helper()

	for _, check := range report.Checks {
		if check.Name == name {
			t.Fatalf("found doctor check %q, want it skipped: %#v", name, check)
		}
	}
}

func successfulDoctorDeps() doctorDeps {
	return doctorDeps{
		gitLandingCredential: func(context.Context, string) error { return nil },
		cacheCapacityBytes:   func(string) (uint64, error) { return 1 << 50, nil },
		inspectCaches: func(context.Context) toolcache.Report {
			return toolcache.Report{BuildPath: "/cache/build", ModulePath: "/cache/modules"}
		},
		loadWorkflow: func(string) (workflowconfig.Workflow, error) {
			return workflowconfig.Workflow{Config: validDoctorWorkflow("/repo")}, nil
		},
		lookupEnv: func(key string) string {
			if key == "GITHUB_TOKEN" {
				return "token"
			}
			if key == "PATH" {
				return "/usr/bin"
			}
			return ""
		},
		resolveCommandOnPath: func(pathValue string, executable string) (string, error) {
			return filepath.Join(pathValue, executable), nil
		},
		resolveCommandInDir: func(_ context.Context, _ string, _ []string, executable string) (string, error) {
			return "/usr/bin/" + executable, nil
		},
		runCommandInDir: func(context.Context, string, []string, string, ...string) error {
			return nil
		},
		codexInitialize: func(context.Context, string, []string) error {
			return nil
		},
		httpDo: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("health unavailable")
		},
		githubScopes: func(context.Context, string) ([]string, error) {
			return []string{"repo", "read:org", "read:project", "project"}, nil
		},
		githubReadiness: func(context.Context, ghconnector.Config, ghconnector.ReadinessConfig) ([]ghconnector.ReadinessCheck, error) {
			return []ghconnector.ReadinessCheck{
				{Name: "GitHub readiness", Status: ghconnector.ReadinessOK, Detail: "ready"},
			}, nil
		},
		githubMergeSettings: func(context.Context, workflowconfig.Config, string) (ghconnector.RepositoryMergeSettings, error) {
			return ghconnector.RepositoryMergeSettings{AllowSquashMerge: true}, nil
		},
		githubRepositoryInfo: func(_ context.Context, _ workflowconfig.Config, repository string) (ghconnector.RepositoryInfo, error) {
			return ghconnector.RepositoryInfo{
				ID:            1,
				NameWithOwner: repository,
				Private:       true,
				Visibility:    "private",
				DefaultBranch: "main",
			}, nil
		},
		githubLabels: func(_ context.Context, cfg workflowconfig.Config, _ string) ([]string, error) {
			return []string{
				cfg.Agent.AutoPromote.OptoutLabel,
				cfg.Agent.MaxSessionTokenOverrideLabel,
			}, nil
		},
		listen: func(string, string) (net.Listener, error) {
			return fakeDoctorListener{addr: fakeDoctorAddr("127.0.0.1:49152")}, nil
		},
		gitWorkTree: func(context.Context, string) error {
			return nil
		},
		gitWorktrees: func(context.Context, string) ([]doctorGitWorktree, error) {
			return nil, nil
		},
		workflowSourcePolicy: func(_ context.Context, projectID string, _ globalconfig.Project, _ string, _ string) doctorCheck {
			return doctorCheck{
				Name:   "Project " + projectID + " workflow source policy",
				Status: doctorOK,
				Detail: "workflow source policy verified",
			}
		},
		executable: func() (string, error) {
			return filepath.Join("Users", "example-user", "go", "bin", "detent"), nil
		},
		shipSkillProbe: func(string) (doctorShipSkill, error) {
			return doctorShipSkill{Version: "1.6.0", Path: "/plugins/go-workflow/1.6.0/skills/ship/SKILL.md"}, nil
		},
		modelCatalogProbe: func(context.Context, workflowconfig.AgentBackend) (int, error) {
			return 2, nil
		},
		now: time.Now,
	}
}

type fakeDoctorListener struct {
	addr     net.Addr
	closeErr error
}

func (l fakeDoctorListener) Accept() (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func (l fakeDoctorListener) Close() error {
	return l.closeErr
}

func (l fakeDoctorListener) Addr() net.Addr {
	return l.addr
}

type fakeDoctorAddr string

func (a fakeDoctorAddr) Network() string {
	return "tcp"
}

func (a fakeDoctorAddr) String() string {
	return string(a)
}

type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func occupiedDoctorPort(t *testing.T, host string, statusCode int, body string) int {
	t.Helper()

	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("Listen(%q) error = %v", host, err)
	}
	port := doctorPortFromAddr(t, listener.Addr())

	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("Write() error = %v", err)
		}
	})}}
	server.Start()
	t.Cleanup(server.Close)

	return port
}

func doctorPortFromAddr(t *testing.T, addr net.Addr) int {
	t.Helper()

	_, portText, err := net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatalf("SplitHostPort(%q) error = %v", addr.String(), err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("Atoi(%q) error = %v", portText, err)
	}
	return port
}

func TestDoctorTimedOutChecksUsesJobTimeoutStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		job        doctorCheckJob
		err        error
		wantStatus doctorStatus
		wantPrefix string
	}{
		{name: "default fails", job: doctorCheckJob{Name: "Project detent checks"}, err: context.DeadlineExceeded, wantStatus: doctorFail, wantPrefix: "timed out after 30s"},
		{name: "cache scan warns", job: doctorCheckJob{Name: "Host native toolchain caches", TimeoutStatus: doctorWarn}, err: context.DeadlineExceeded, wantStatus: doctorWarn, wantPrefix: "inconclusive: timed out after 30s"},
		{name: "cancelled cache scan still fails", job: doctorCheckJob{Name: "Host native toolchain caches", TimeoutStatus: doctorWarn}, err: context.Canceled, wantStatus: doctorFail, wantPrefix: "timed out after 30s: context canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			checks := doctorTimedOutChecks(tt.job, doctorCheckSnapshot{}, 30*time.Second, tt.err)
			if len(checks) != 1 || checks[0].Status != tt.wantStatus || !strings.HasPrefix(checks[0].Detail, tt.wantPrefix) || checks[0].Name != tt.job.Name {
				t.Fatalf("doctorTimedOutChecks() = %#v, want one %s check with detail prefix %q", checks, tt.wantStatus, tt.wantPrefix)
			}
		})
	}
}
