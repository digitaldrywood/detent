//go:build !windows

package cli

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestRunnerReportsCodexWorkerSignIn(t *testing.T) {
	const signedIn = `{"account":{"type":"chatgpt"}}` + "\n"
	const signedOut = `{"account":null,"requiresOpenaiAuth":true}` + "\n"
	for _, test := range []struct {
		name, ambient, worker, want string
	}{
		{"worker signed out", signedIn, signedOut, runnerauth.BackendSignInFailed},
		{"worker signed in", signedOut, signedIn, runnerauth.BackendSignedIn},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			checkout(t, root)
			ambient := filepath.Join(root, "codex-home")
			t.Setenv("HOME", root)
			t.Setenv("CODEX_HOME", ambient)
			t.Setenv("DETENT_SERVICE_MANAGER", "test")
			prepared, err := codexprofile.PrepareCommandForRuntime("codex app-server")
			if err != nil {
				t.Fatal(err)
			}
			worker := prepared.Environment["CODEX_HOME"]
			for home, account := range map[string]string{ambient: test.ambient, worker: test.worker} {
				if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(account), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server := filepath.Join(root, "app-server")
			script := `#!/bin/sh
while IFS= read -r request; do
  case "$request" in
    *'"method":"initialize"'*) result='{"userAgent":"fixture"}' ;;
    *'"method":"initialized"'*) continue ;;
    *'"method":"account/read"'*) IFS= read -r result < "$CODEX_HOME/auth.json" || exit 1 ;;
    *) exit 2 ;;
  esac
  id=${request#*'"id":'}
  id=${id%%,*}
  id=${id%%'}'*}
  printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done
`
			if err := os.WriteFile(server, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			workflow := filepath.Join(root, "WORKFLOW.md")
			command := strconv.Quote(server) + " app-server"
			content := "---\ntracker:\n  kind: hub_native\ncodex:\n  command: " + strconv.Quote(command) + "\n---\nWork the issue.\n"
			if err := os.WriteFile(workflow, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := globalconfig.Config{Projects: []globalconfig.Project{{ID: "example", Workdir: root, Workflow: workflow}}}
			checks := collectRunnerLocalChecks(t.Context(), cfg, "example", func(context.Context, doctorConfig) doctorReport {
				return doctorReport{}
			}, probeRunnerProviderAuth)
			want := runnerauth.BackendSignIn{ID: "codex", Kind: "codex", Status: test.want}
			if len(checks.BackendSignIn) != 1 || checks.BackendSignIn[0] != want {
				t.Fatalf("reported sign-in = %+v, want %+v", checks.BackendSignIn, want)
			}
		})
	}
}

func TestProbeRunnerIsolationNativeFailures(t *testing.T) {

	for _, test := range []struct {
		name, failingCommand, output string
		isolationAvailable           bool
	}{
		{"version failure", "--version", "version probe failed", false},
		{"signed-out backend can support isolation", "login status", "Not logged in", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			t.Setenv("CODEX_HOME", root)
			t.Setenv("DETENT_SERVICE_MANAGER", "test")
			script := filepath.Join(root, "codex-probe")
			content := "#!/bin/sh\nif [ \"$*\" = " + strconv.Quote(test.failingCommand) + " ]; then\necho " + strconv.Quote(test.output) + " >&2\nexit 1\nfi\nif [ \"$1\" = --version ]; then echo 'codex-cli 0.160.0'; exit 0; fi\necho 'unexpected sandbox probe' >&2\nexit 1\n"
			if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
				t.Fatal(err)
			}
			workflow := filepath.Join(root, "WORKFLOW.md")
			content = "---\ntracker:\n  kind: hub_native\ncodex:\n  command: " + strconv.Quote(strconv.Quote(script)+" app-server") + "\nworkspace:\n  root: " + filepath.Join(root, "workspaces") + "\n---\nTest prompt\n"
			if err := os.WriteFile(workflow, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			report, problems := probeRunnerIsolation(t.Context(), globalconfig.Config{Projects: []globalconfig.Project{{ID: "example-project", Workdir: root, Workflow: workflow}}})
			if test.isolationAvailable {
				if len(report) != 1 || !report.Supports(isolation.NativeTrusted) {
					t.Fatalf("sign-in status changed native isolation capabilities: %#v", report)
				}
				for _, problem := range problems {
					if strings.HasSuffix(problem.Check, test.failingCommand) {
						t.Fatalf("isolation probe reported sign-in output: %+v", problem)
					}
				}
				return
			}
			if len(report) != 1 || report.Supports(isolation.NativeTrusted) || report.Supports(isolation.Sandbox) {
				t.Fatalf("failed native checks advertised capability: %#v", report)
			}
			if len(problems) != 1 {
				t.Fatalf("problems = %+v", problems)
			}
			problem := problems[0]
			if problem.ProjectID != "example-project" || !strings.HasSuffix(problem.Check, test.failingCommand) || !strings.Contains(problem.ErrorOutput, test.output) {
				t.Fatalf("native failure lost actionable diagnostic: %+v", problem)
			}
		})
	}
}

func TestBackendProbeReapsChildrenAfterParentExits(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := backendProbeCommand(ctx, "sh -c 'sleep 30 & echo $!'", "sh", nil)
	output, err := runBackendProbe(ctx, cmd)
	if err == nil {
		t.Fatal("probe did not report inherited output pipes")
	}
	pid := strings.TrimSpace(string(output))
	if _, err := strconv.Atoi(pid); err != nil {
		t.Fatalf("child PID = %q: %v", pid, err)
	}
	status, err := exec.CommandContext(ctx, "ps", "-o", "stat=", "-p", pid).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("inspect child %s: %v", pid, err)
		}
		return
	}
	if state := strings.TrimSpace(string(status)); state != "" && !strings.HasPrefix(state, "Z") {
		t.Fatalf("probe left child %s running with state %s", pid, state)
	}
}

func TestProbeRunnerProviderAuthClaudeCode(t *testing.T) {
	for _, test := range []struct {
		name, response, exit string
		signedIn             bool
	}{
		{"signed in with stderr", `{"loggedIn":true}`, "0", true},
		{"signed out", `{"loggedIn":false}`, "0", false},
		{"command failed", `{"loggedIn":true}`, "1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "auth-probe")
			content := "#!/bin/sh\n[ \"$*\" = 'auth status --json' ] || exit 2\nprintf '%s\\n' '" + test.response + "'\nprintf '%s\\n' 'diagnostic' >&2\nexit " + test.exit + "\n"
			if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
				t.Fatal(err)
			}
			backend := workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendClaudeCode, Command: strconv.Quote(script)}
			if got := probeRunnerProviderAuth(t.Context(), backend); got != test.signedIn {
				t.Fatalf("signed in = %t, want %t", got, test.signedIn)
			}
		})
	}
}

func TestRunnerCodexSignInRefresh(t *testing.T) {
	if address := os.Getenv("DETENT_TEST_LOGIN_PROBE_ADDRESS"); address != "" {
		connection, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		var data [1]byte
		if _, err := connection.Read(data[:]); err != nil {
			t.Fatal(err)
		}
		return
	}

	home := t.TempDir()
	t.Setenv("DETENT_SERVICE_MANAGER", "test")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(home, "codex-probe")
	marker := filepath.Join(home, "signed-in")
	observed := filepath.Join(home, "observed-home")
	content := "#!/bin/sh\nprintf '%s' \"$CODEX_HOME\" > " + strconv.Quote(observed) + "\nif test -f " + strconv.Quote(marker) + "; then\nif test -n \"$DETENT_TEST_LOGIN_PROBE_ADDRESS\"; then exec " + strconv.Quote(executable) + " -test.run=^TestRunnerCodexSignInRefresh$ -- \"$@\"; fi\nexit 0\nfi\necho 'Not logged in' >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	backend := workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendCodex, Command: strconv.Quote(script) + " app-server"}
	err = probeBackendSignIn(t.Context(), backend)
	if err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("auth error=%v", err)
	}
	prepared, err := codexprofile.PrepareCommandForRuntime("codex app-server")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := os.ReadFile(observed)
	if err != nil || string(profile) != prepared.Environment["CODEX_HOME"] {
		t.Fatalf("profile=%q error=%v", profile, err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := probeBackendSignIn(t.Context(), backend); err != nil {
		t.Fatalf("sign-in did not clear: %v", err)
	}
	for _, test := range []struct {
		name string
		want error
	}{
		{"parent cancelled", context.Canceled},
		{"parent deadline", context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			t.Setenv("DETENT_TEST_LOGIN_PROBE_ADDRESS", listener.Addr().String())
			ctx := &controlledRuntimeCommandContext{
				deadline: time.Now().Add(3 * time.Second),
				done:     make(chan struct{}),
				value:    t.Context().Value,
			}
			defer ctx.cancel(context.Canceled)
			done := make(chan error, 1)
			go func() {
				defer listener.Close()
				done <- probeBackendSignIn(ctx, backend)
			}()
			connection, err := listener.Accept()
			if err != nil {
				t.Fatalf("probe exited before login readiness: accept=%v probe=%v", err, <-done)
			}
			defer connection.Close()
			ctx.cancel(test.want)
			err = <-done
			if !errors.Is(err, test.want) {
				t.Fatalf("probe lost parent error: %v", err)
			}
			problem := backendReadinessProblem("example-project/codex", backend.Kind, isolation.NativeTrusted, runtime.GOOS, err)
			if problem.Code != "backend_probe_failed" || problem.FixCommand != "" || strings.Contains(problem.FixHint, "Sign in") || !strings.Contains(problem.Check, "login status") {
				t.Fatalf("cancelled probe recommended backend repair: %+v", problem)
			}
		})
	}
}

func TestProbeBackendEnvironmentHomeFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		base        map[string]string
		envHome     string
		envHomeSet  bool
		fallback    string
		fallbackErr error
		want        map[string]string
	}{
		{
			name:       "unset process HOME falls back to resolved user home",
			envHomeSet: false,
			fallback:   "/Users/operator",
			want:       map[string]string{"HOME": "/Users/operator"},
		},
		{
			name:       "empty process HOME falls back to resolved user home",
			envHome:    "   ",
			envHomeSet: true,
			fallback:   "/Users/operator",
			want:       map[string]string{"HOME": "/Users/operator"},
		},
		{
			name:       "present process HOME leaves overrides nil",
			envHome:    "/Users/process-home",
			envHomeSet: true,
			fallback:   "/Users/operator",
			want:       nil,
		},
		{
			name: "preserves explicit Antigravity options.home isolation",
			base: map[string]string{
				"HOME":                               "/Users/isolated-agy",
				antigravity.ForceFileTokenStorageEnv: "1",
			},
			envHomeSet: false,
			fallback:   "/Users/operator",
			want: map[string]string{
				"HOME":                               "/Users/isolated-agy",
				antigravity.ForceFileTokenStorageEnv: "1",
			},
		},
		{
			name:       "preserves existing base entries without mutating caller map",
			base:       map[string]string{"CODEX_HOME": "/Users/operator/.codex"},
			envHomeSet: false,
			fallback:   "/Users/operator",
			want: map[string]string{
				"CODEX_HOME": "/Users/operator/.codex",
				"HOME":       "/Users/operator",
			},
		},
		{
			name:        "returns base unchanged when fallback fails",
			base:        map[string]string{"CODEX_HOME": "/Users/operator/.codex"},
			envHomeSet:  false,
			fallbackErr: errors.New("no home"),
			want:        map[string]string{"CODEX_HOME": "/Users/operator/.codex"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var baseSnapshot map[string]string
			if tc.base != nil {
				baseSnapshot = make(map[string]string, len(tc.base))
				for k, v := range tc.base {
					baseSnapshot[k] = v
				}
			}
			lookup := func(key string) (string, bool) {
				if key == "HOME" {
					return tc.envHome, tc.envHomeSet
				}
				return "", false
			}
			got := probeBackendEnvironment(tc.base, lookup, func() (string, error) {
				return tc.fallback, tc.fallbackErr
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("probeBackendEnvironment() = %#v, want %#v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.base, baseSnapshot) {
				t.Fatalf("base map mutated: got %#v, want %#v", tc.base, baseSnapshot)
			}
		})
	}
}

func TestProbeBackendSignInPopulatesHomeWhenUnset(t *testing.T) {
	current, err := user.Current()
	if err != nil || strings.TrimSpace(current.HomeDir) == "" {
		t.Fatalf("user.Current() = %+v, err = %v", current, err)
	}
	isolatedHome := t.TempDir()
	var agyOptions workflowconfig.BackendOptions
	if err := yaml.Unmarshal([]byte("home: "+isolatedHome), &agyOptions); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}

	tests := []struct {
		name               string
		kind               string
		options            workflowconfig.BackendOptions
		commandSuffix      string
		scriptBody         string
		wantHome           string
		wantForceFileToken string
	}{
		{
			name:       "claude auth status receives resolved HOME when process HOME is unset",
			kind:       workflowconfig.AgentBackendClaudeCode,
			scriptBody: "#!/bin/sh\nprintf '%s' \"$HOME\" > \"$OBSERVED_HOME\"\nprintf '%s' \"$AGY_CLI_FORCE_FILE_TOKEN_STORAGE\" > \"$OBSERVED_FORCE\"\nprintf '{\"loggedIn\":true}\\n'\n",
			wantHome:   current.HomeDir,
		},
		{
			name:          "codex login status receives resolved HOME when process HOME is unset",
			kind:          workflowconfig.AgentBackendCodex,
			commandSuffix: " app-server",
			scriptBody:    "#!/bin/sh\nprintf '%s' \"$HOME\" > \"$OBSERVED_HOME\"\nprintf '%s' \"$AGY_CLI_FORCE_FILE_TOKEN_STORAGE\" > \"$OBSERVED_FORCE\"\nexit 0\n",
			wantHome:      current.HomeDir,
		},
		{
			name:               "antigravity options.home preserves isolated HOME and file token storage when process HOME is unset",
			kind:               workflowconfig.AgentBackendAntigravity,
			options:            agyOptions,
			scriptBody:         "#!/bin/sh\nprintf '%s' \"$HOME\" > \"$OBSERVED_HOME\"\nprintf '%s' \"$AGY_CLI_FORCE_FILE_TOKEN_STORAGE\" > \"$OBSERVED_FORCE\"\nexit 0\n",
			wantHome:           isolatedHome,
			wantForceFileToken: "1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "probe")
			observedHome := filepath.Join(dir, "observed-home")
			observedForce := filepath.Join(dir, "observed-force")
			if err := os.WriteFile(script, []byte(tc.scriptBody), 0o700); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			t.Setenv("DETENT_SERVICE_MANAGER", "test")
			t.Setenv("CODEX_HOME", filepath.Join(dir, "codex-home"))
			t.Setenv("OBSERVED_HOME", observedHome)
			t.Setenv("OBSERVED_FORCE", observedForce)
			t.Setenv(antigravity.ForceFileTokenStorageEnv, "")
			if err := os.Unsetenv(antigravity.ForceFileTokenStorageEnv); err != nil {
				t.Fatalf("Unsetenv(%s) error = %v", antigravity.ForceFileTokenStorageEnv, err)
			}
			t.Setenv("HOME", "")
			if err := os.Unsetenv("HOME"); err != nil {
				t.Fatalf("Unsetenv(HOME) error = %v", err)
			}

			backend := workflowconfig.AgentBackend{
				Kind:    tc.kind,
				Command: strconv.Quote(script) + tc.commandSuffix,
				Options: tc.options,
			}
			if err := probeBackendSignIn(t.Context(), backend); err != nil {
				t.Fatalf("probeBackendSignIn() error = %v", err)
			}
			gotHome, err := os.ReadFile(observedHome)
			if err != nil {
				t.Fatalf("ReadFile(observed-home) error = %v", err)
			}
			if string(gotHome) != tc.wantHome {
				t.Fatalf("child HOME = %q, want %q", string(gotHome), tc.wantHome)
			}
			gotForce, err := os.ReadFile(observedForce)
			if err != nil {
				t.Fatalf("ReadFile(observed-force) error = %v", err)
			}
			if string(gotForce) != tc.wantForceFileToken {
				t.Fatalf("child %s = %q, want %q", antigravity.ForceFileTokenStorageEnv, string(gotForce), tc.wantForceFileToken)
			}
		})
	}
}
