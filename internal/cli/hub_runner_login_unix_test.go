//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}

type loginTestProjectSpec struct {
	id         string
	workflow   string
	skipCommit bool
}

func runGitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Detent Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Detent Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func setupLoginRunnerConfig(t *testing.T, root string, projects []loginTestProjectSpec) string {
	t.Helper()
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	workspaceRoot := filepath.Join(root, "runner-workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	projectIDs := make([]tracker.ProjectID, 0, len(projects))
	byID := make(map[string]loginTestProjectSpec, len(projects))
	for _, p := range projects {
		projectIDs = append(projectIDs, tracker.ProjectID(p.id))
		byID[p.id] = p
		checkout := filepath.Join(workspaceRoot, p.id)
		if err := os.MkdirAll(checkout, 0o700); err != nil {
			t.Fatal(err)
		}
		remoteURL := "https://github.com/example-org/" + p.id + ".git"
		runGitCommand(t, checkout, "init", "-q", "-b", "main")
		runGitCommand(t, checkout, "remote", "add", "origin", remoteURL)
		runGitCommand(t, checkout, "config", "url."+checkout+".insteadOf", remoteURL)
		if !p.skipCommit {
			wf := p.workflow
			if strings.HasPrefix(wf, "---\n") && !strings.Contains(wf, "\ntracker:") {
				wf = "---\ntracker:\n  kind: hub_native\n  repository: example-org/" + p.id + "\n" + strings.TrimPrefix(wf, "---\n")
			}
			if err := os.WriteFile(filepath.Join(checkout, "WORKFLOW.md"), []byte(wf), 0o600); err != nil {
				t.Fatal(err)
			}
			runGitCommand(t, checkout, "add", "WORKFLOW.md")
			runGitCommand(t, checkout, "commit", "-q", "--no-gpg-sign", "-m", "init workflow")
		}
	}

	privateDir := filepath.Join(root, "runner-private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(privateDir, "identity.json")
	var identity runnerauth.Identity
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v2/capabilities":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"protocol_majors":        []int{2},
				"event_schema_versions":  []int{1},
				"features":               []string{"native_issues", "scoped_runner_identity"},
				"minimum_runner_version": "0.1.0",
			})
		case r.URL.Path == "/api/v2/organizations/org_example/runners/"+identity.RunnerID:
			_ = json.NewEncoder(w).Encode(identity)
		case strings.HasPrefix(r.URL.Path, "/api/v2/organizations/org_example/projects/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/organizations/org_example/projects/")
			if _, ok := byID[id]; !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(tracker.NativeProject{
				ID:             tracker.ProjectID(id),
				OrganizationID: "org_example",
				Repository:     "example-org/" + id,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	file, err := runnerauth.Initialize(identityPath, server.URL)
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	identity = runnerauth.Identity{
		Binding:        file.Identity.Binding,
		OrganizationID: "org_example",
		Scope:          "selected",
		ProjectIDs:     projectIDs,
		Operations:     []string{runnerauth.Read},
		ExpiresAt:      time.Now().Add(time.Hour).UTC(),
	}
	token, err := apikey.GenerateToken()
	if err != nil {
		t.Fatalf("apikey.GenerateToken() error = %v", err)
	}
	file.Identity = identity
	file.Credential = token
	if err := runnerauth.Save(identityPath, file); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	globalYAML := fmt.Sprintf(`apiVersion: detent/v1
kind: GlobalConfig
workspace_root: %q
client:
  hub_url: %q
  identity_file: %q
  organization_id: org_example
`, workspaceRoot, server.URL, identityPath)
	cfgPath := filepath.Join(privateDir, "global.yaml")
	if err := os.WriteFile(cfgPath, []byte(globalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func executeHubRunnerLogin(t *testing.T, ctx context.Context, stdin io.Reader, args ...string) (string, string, error) {
	t.Helper()
	cmd := newHubRunnerCommand("test", func(string) string { return "" })
	var stdout, stderr bytes.Buffer
	if stdin != nil {
		cmd.SetIn(stdin)
	}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"login"}, args...))
	err := cmd.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

const fakeAgyScript = `#!/bin/sh
set -eu
log="${FAKE_LOG:?}"
state_file="$HOME/agy-auth-state"
printf 'CMD=%s HOME=%s FORCE=%s\n' "$*" "$HOME" "${AGY_CLI_FORCE_FILE_TOKEN_STORAGE:-}" >> "$log"
case "$1" in
  login)
    if [ "${2:-}" = "--status" ]; then
      if [ -f "$state_file" ]; then
        printf 'Signed in as %s\n' "$(cat "$state_file")"
        exit 0
      fi
      printf 'Error: not signed in\n' >&2
      exit 1
    fi
    if [ "${FAKE_FAIL_LOGIN:-}" = "1" ]; then
      printf 'login failed\n' >&2
      exit 1
    fi
    mkdir -p "$HOME"
    printf '%s' "${FAKE_ACCOUNT:-runner-agy@example.com}" > "$state_file"
    exit 0
    ;;
  logout)
    rm -f "$state_file"
    exit 0
    ;;
  models)
    if [ "${FAKE_FAIL_PROBE:-}" = "1" ]; then
      printf 'probe failed\n' >&2
      exit 1
    fi
    if [ -f "$state_file" ]; then
      printf 'gemini-4-neon-medium\n'
      exit 0
    fi
    printf 'not signed in\n' >&2
    exit 1
    ;;
esac
exit 1
`

const fakeCodexScript = `#!/bin/sh
set -eu
log="${FAKE_LOG:?}"
target_home="${CODEX_HOME:-$HOME/.codex}"
state_file="$target_home/auth.json"
printf 'CMD=%s HOME=%s CODEX_HOME=%s\n' "$*" "$HOME" "${CODEX_HOME:-}" >> "$log"
case "$1" in
  login)
    if [ "${2:-}" = "status" ]; then
      if [ "${FAKE_FAIL_PROBE:-}" = "1" ]; then
        printf 'probe failed\n' >&2
        exit 1
      fi
      if [ -f "$state_file" ]; then
        printf 'Logged in using ChatGPT (%s)\n' "$(cat "$state_file")"
        exit 0
      fi
      printf 'Not logged in\n' >&2
      exit 1
    fi
    if [ "${FAKE_FAIL_LOGIN:-}" = "1" ]; then
      printf 'login failed\n' >&2
      exit 1
    fi
    mkdir -p "$target_home"
    printf '%s' "${FAKE_ACCOUNT:-runner-codex@example.com}" > "$state_file"
    exit 0
    ;;
  logout)
    rm -f "$state_file"
    exit 0
    ;;
esac
exit 1
`

const fakeClaudeScript = `#!/bin/sh
set -eu
log="${FAKE_LOG:?}"
target_dir="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
state_file="$target_dir/auth-state"
printf 'CMD=%s HOME=%s CLAUDE_CONFIG_DIR=%s\n' "$*" "$HOME" "${CLAUDE_CONFIG_DIR:-}" >> "$log"
if [ "$1" = "auth" ]; then
  case "${2:-}" in
    status)
      if [ "${FAKE_FAIL_PROBE:-}" = "1" ]; then
        printf '{"loggedIn":false}\n'
        exit 0
      fi
      if [ -f "$state_file" ]; then
        printf '{"loggedIn":true,"email":"%s"}\n' "$(cat "$state_file")"
        exit 0
      fi
      printf '{"loggedIn":false}\n'
      exit 0
      ;;
    login)
      if [ "${FAKE_FAIL_LOGIN:-}" = "1" ]; then
        printf 'login failed\n' >&2
        exit 1
      fi
      mkdir -p "$target_dir"
      printf '%s' "${FAKE_ACCOUNT:-runner-claude@example.com}" > "$state_file"
      exit 0
      ;;
    logout)
      rm -f "$state_file"
      exit 0
      ;;
  esac
fi
exit 1
`

func TestHubRunnerLoginProviders(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping runner login PTY subprocess integration test in -short mode")
	}
	tests := []struct {
		name                 string
		target               string
		kind                 string
		withConfiguredHome   bool
		wantLoginCmdSubstr   string
		wantForceFileStorage string
	}{
		{
			name:                 "antigravity with options.home",
			target:               "antigravity",
			kind:                 "antigravity",
			withConfiguredHome:   true,
			wantLoginCmdSubstr:   "CMD=login",
			wantForceFileStorage: "1",
		},
		{
			name:                 "antigravity without options.home via agy alias",
			target:               "agy",
			kind:                 "antigravity",
			withConfiguredHome:   false,
			wantLoginCmdSubstr:   "CMD=login",
			wantForceFileStorage: "",
		},
		{
			name:               "codex with configured CODEX_HOME",
			target:             "codex",
			kind:               "codex",
			withConfiguredHome: true,
			wantLoginCmdSubstr: "CMD=login",
		},
		{
			name:               "codex without configured CODEX_HOME",
			target:             "codex",
			kind:               "codex",
			withConfiguredHome: false,
			wantLoginCmdSubstr: "CMD=login",
		},
		{
			name:               "claude with configured CLAUDE_CONFIG_DIR",
			target:             "claude",
			kind:               "claude_code",
			withConfiguredHome: true,
			wantLoginCmdSubstr: "CMD=auth login",
		},
		{
			name:               "claude without configured CLAUDE_CONFIG_DIR",
			target:             "claude",
			kind:               "claude_code",
			withConfiguredHome: false,
			wantLoginCmdSubstr: "CMD=auth login",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			personalHome := filepath.Join(root, "personal-home")
			if err := os.MkdirAll(filepath.Join(personalHome, ".codex"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(personalHome, ".claude"), 0o700); err != nil {
				t.Fatal(err)
			}
			personalAgyMarker := filepath.Join(personalHome, "agy-auth-state")
			personalCodexMarker := filepath.Join(personalHome, ".codex", "auth.json")
			personalClaudeMarker := filepath.Join(personalHome, ".claude", "auth-state")
			if tt.withConfiguredHome {
				if err := os.WriteFile(personalAgyMarker, []byte("personal@example.com"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(personalCodexMarker, []byte("personal@example.com"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(personalClaudeMarker, []byte("personal@example.com"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			logFile := filepath.Join(root, "invocations.log")
			t.Setenv("HOME", personalHome)
			t.Setenv("FAKE_LOG", logFile)
			t.Setenv("DETENT_SERVICE_MANAGER", "test")
			t.Setenv("CODEX_HOME", "")
			if err := os.Unsetenv("CODEX_HOME"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			if err := os.Unsetenv("CLAUDE_CONFIG_DIR"); err != nil {
				t.Fatal(err)
			}
			t.Setenv(antigravity.ForceFileTokenStorageEnv, "")
			if err := os.Unsetenv(antigravity.ForceFileTokenStorageEnv); err != nil {
				t.Fatal(err)
			}

			configuredHome := filepath.Join(root, "configured-home")
			var workflow string
			var expectedStateFile string
			switch tt.kind {
			case "antigravity":
				bin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
				if tt.withConfiguredHome {
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", bin, configuredHome)
					expectedStateFile = filepath.Join(configuredHome, "agy-auth-state")
				} else {
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n---\nRun.\n", bin)
					expectedStateFile = filepath.Join(personalHome, "agy-auth-state")
				}
			case "codex":
				bin := writeExecutableScript(t, root, "fake-codex", fakeCodexScript)
				if tt.withConfiguredHome {
					cmd := fmt.Sprintf("CODEX_HOME=%q %q app-server", configuredHome, bin)
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-worker\n      kind: codex\n      command: %q\n---\nRun.\n", cmd)
					expectedStateFile = filepath.Join(configuredHome, "auth.json")
				} else {
					cmd := fmt.Sprintf("%q app-server", bin)
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-worker\n      kind: codex\n      command: %q\n---\nRun.\n", cmd)
					expectedStateFile = filepath.Join(personalHome, ".codex", "auth.json")
				}
			case "claude_code":
				bin := writeExecutableScript(t, root, "fake-claude", fakeClaudeScript)
				if tt.withConfiguredHome {
					cmd := fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", configuredHome, bin)
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: claude-worker\n      kind: claude_code\n      command: %q\n---\nRun.\n", cmd)
					expectedStateFile = filepath.Join(configuredHome, "auth-state")
				} else {
					workflow = fmt.Sprintf("---\nagents:\n  backends:\n    - id: claude-worker\n      kind: claude_code\n      command: %q\n---\nRun.\n", bin)
					expectedStateFile = filepath.Join(personalHome, ".claude", "auth-state")
				}
			}

			cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
				{id: "prj_example", workflow: workflow},
			})

			stdout, _, err := executeHubRunnerLogin(t, t.Context(), nil, tt.target, "--config", cfgPath)
			if err != nil {
				t.Fatalf("login %s error = %v (stdout=%q)", tt.target, err, stdout)
			}
			if _, err := os.Stat(expectedStateFile); err != nil {
				t.Fatalf("expected auth state file %s to be written: %v", expectedStateFile, err)
			}

			logBytes, err := os.ReadFile(logFile)
			if err != nil {
				t.Fatalf("ReadFile(log) error = %v", err)
			}
			logText := string(logBytes)
			if !strings.Contains(logText, tt.wantLoginCmdSubstr) {
				t.Fatalf("log missing %q:\n%s", tt.wantLoginCmdSubstr, logText)
			}
			if tt.kind == "antigravity" {
				wantForce := "FORCE=" + tt.wantForceFileStorage
				if !strings.Contains(logText, wantForce) {
					t.Fatalf("log missing %q:\n%s", wantForce, logText)
				}
				wantHome := "HOME=" + personalHome
				if tt.withConfiguredHome {
					wantHome = "HOME=" + configuredHome
				}
				if !strings.Contains(logText, wantHome) {
					t.Fatalf("log missing %q:\n%s", wantHome, logText)
				}
			}
			if tt.kind == "codex" && tt.withConfiguredHome {
				wantLine := fmt.Sprintf("CMD=login HOME=%s CODEX_HOME=%s", personalHome, configuredHome)
				if !strings.Contains(logText, wantLine) {
					t.Fatalf("codex login did not target source home %q:\n%s", wantLine, logText)
				}
			}
			if tt.kind == "claude_code" && tt.withConfiguredHome {
				wantLine := fmt.Sprintf("CMD=auth login HOME=%s CLAUDE_CONFIG_DIR=%s", personalHome, configuredHome)
				if !strings.Contains(logText, wantLine) {
					t.Fatalf("claude login did not target configured CLAUDE_CONFIG_DIR %q:\n%s", wantLine, logText)
				}
			}

			if tt.withConfiguredHome {
				for _, marker := range []string{personalAgyMarker, personalCodexMarker, personalClaudeMarker} {
					got, err := os.ReadFile(marker)
					if err != nil {
						t.Fatalf("ReadFile(%s) error = %v", marker, err)
					}
					if string(got) != "personal@example.com" {
						t.Fatalf("personal home file %s was modified to %q, want %q", marker, string(got), "personal@example.com")
					}
				}
			}
		})
	}
}

func TestHubRunnerLoginNoBrowser(t *testing.T) {
	root := t.TempDir()
	personalHome := filepath.Join(root, "home")
	if err := os.MkdirAll(personalHome, 0o700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "invocations.log")
	t.Setenv("HOME", personalHome)
	t.Setenv("FAKE_LOG", logFile)
	t.Setenv("DETENT_SERVICE_MANAGER", "test")

	agyBin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
	codexBin := writeExecutableScript(t, root, "fake-codex", fakeCodexScript)
	claudeBin := writeExecutableScript(t, root, "fake-claude", fakeClaudeScript)

	agyHome := filepath.Join(root, "agy-home")
	codexHome := filepath.Join(root, "codex-home")
	claudeHome := filepath.Join(root, "claude-home")

	workflow := fmt.Sprintf(`---
agents:
  backends:
    - id: agy-worker
      kind: antigravity
      command: %q
      options:
        home: %q
    - id: codex-worker
      kind: codex
      command: %q
    - id: claude-worker
      kind: claude_code
      command: %q
---
Run.
`, agyBin, agyHome, fmt.Sprintf("CODEX_HOME=%q %q app-server", codexHome, codexBin), fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", claudeHome, claudeBin))

	cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
		{id: "prj_example", workflow: workflow},
	})

	if _, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--no-browser", "--config", cfgPath); err != nil {
		t.Fatalf("antigravity --no-browser error = %v", err)
	}
	if _, _, err := executeHubRunnerLogin(t, t.Context(), nil, "codex", "--no-browser", "--config", cfgPath); err != nil {
		t.Fatalf("codex --no-browser error = %v", err)
	}
	_, _, claudeErr := executeHubRunnerLogin(t, t.Context(), nil, "claude", "--no-browser", "--config", cfgPath)
	if claudeErr == nil || !strings.Contains(claudeErr.Error(), "--no-browser") {
		t.Fatalf("claude --no-browser error = %v, want --no-browser unsupported error", claudeErr)
	}

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "CMD=login --no-browser") {
		t.Fatalf("expected agy login --no-browser in log:\n%s", logText)
	}
	if !strings.Contains(logText, "CMD=login --device-auth") {
		t.Fatalf("expected codex login --device-auth in log:\n%s", logText)
	}
	if strings.Contains(logText, "CMD=auth login") {
		t.Fatalf("claude login should not have started with --no-browser:\n%s", logText)
	}
}

func TestHubRunnerLoginAlreadySignedInSwitchAndPostProbe(t *testing.T) {
	root := t.TempDir()
	personalHome := filepath.Join(root, "home")
	agyHome := filepath.Join(root, "agy-home")
	if err := os.MkdirAll(personalHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyHome, "agy-auth-state"), []byte("first@example.com"), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "invocations.log")
	t.Setenv("HOME", personalHome)
	t.Setenv("FAKE_LOG", logFile)
	t.Setenv("DETENT_SERVICE_MANAGER", "test")

	agyBin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
	workflow := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", agyBin, agyHome)
	cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
		{id: "prj_example", workflow: workflow},
	})

	t.Run("already signed in without switch leaves account unchanged and names --switch", func(t *testing.T) {
		stdout, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--config", cfgPath)
		if err != nil {
			t.Fatalf("unexpected error = %v", err)
		}
		if !strings.Contains(stdout, "--switch") {
			t.Fatalf("output = %q, want mention of --switch", stdout)
		}
		logBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(logBytes), "CMD=login") || strings.Contains(string(logBytes), "CMD=logout") {
			t.Fatalf("already signed in without --switch should not invoke login/logout:\n%s", string(logBytes))
		}
	})

	t.Run("switch runs logout then login in same environment", func(t *testing.T) {
		if err := os.WriteFile(logFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_ACCOUNT", "second@example.com")
		if _, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--switch", "--config", cfgPath); err != nil {
			t.Fatalf("switch error = %v", err)
		}
		gotAccount, err := os.ReadFile(filepath.Join(agyHome, "agy-auth-state"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotAccount) != "second@example.com" {
			t.Fatalf("account = %q, want second@example.com", string(gotAccount))
		}
		logBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(logBytes)
		logoutIdx := strings.Index(logText, fmt.Sprintf("CMD=logout HOME=%s FORCE=1", agyHome))
		loginIdx := strings.Index(logText, fmt.Sprintf("CMD=login HOME=%s FORCE=1", agyHome))
		probeIdx := strings.Index(logText, fmt.Sprintf("CMD=models HOME=%s FORCE=1", agyHome))
		if logoutIdx < 0 || loginIdx < 0 || probeIdx < 0 || logoutIdx >= loginIdx || loginIdx >= probeIdx {
			t.Fatalf("expected logout -> login -> models in same env, got:\n%s", logText)
		}
	})

	t.Run("failed sign-in after switch logout exits nonzero and reports signed out", func(t *testing.T) {
		t.Setenv("FAKE_FAIL_LOGIN", "1")
		_, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--switch", "--config", cfgPath)
		if err == nil {
			t.Fatal("expected error when sign-in fails after logout")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "signed out") {
			t.Fatalf("error = %q, want mention that backend is now signed out", err.Error())
		}
		if _, statErr := os.Stat(filepath.Join(agyHome, "agy-auth-state")); !os.IsNotExist(statErr) {
			t.Fatalf("expected auth state to be removed after logout, stat err = %v", statErr)
		}
	})

	t.Run("post-login probe failure exits nonzero", func(t *testing.T) {
		t.Setenv("FAKE_FAIL_LOGIN", "")
		t.Setenv("FAKE_FAIL_PROBE", "1")
		_, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--config", cfgPath)
		if err == nil || !strings.Contains(err.Error(), "verification failed") {
			t.Fatalf("error = %v, want sign-in verification failure", err)
		}
	})
}

func TestHubRunnerLoginStatus(t *testing.T) {
	root := t.TempDir()
	personalHome := filepath.Join(root, "home")
	agyHome := filepath.Join(root, "agy-home")
	codexHome := filepath.Join(root, "codex-home")
	claudeHome := filepath.Join(root, "claude-home")
	for _, dir := range []string{personalHome, agyHome, codexHome, claudeHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(agyHome, "agy-auth-state"), []byte("agy@example.com"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeHome, "auth-state"), []byte("claude@example.com"), 0o600); err != nil {
		t.Fatal(err)
	}

	logFile := filepath.Join(root, "invocations.log")
	t.Setenv("HOME", personalHome)
	t.Setenv("FAKE_LOG", logFile)
	t.Setenv("DETENT_SERVICE_MANAGER", "test")

	agyBin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
	codexBin := writeExecutableScript(t, root, "fake-codex", fakeCodexScript)
	claudeBin := writeExecutableScript(t, root, "fake-claude", fakeClaudeScript)

	workflow := fmt.Sprintf(`---
agents:
  backends:
    - id: agy-worker
      kind: antigravity
      command: %q
      options:
        home: %q
    - id: codex-worker
      kind: codex
      command: %q
    - id: claude-worker
      kind: claude_code
      command: %q
    - id: disabled-codex
      kind: codex
      disabled: true
      command: %q
---
Run.
`, agyBin, agyHome, fmt.Sprintf("CODEX_HOME=%q %q app-server", codexHome, codexBin), fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", claudeHome, claudeBin), fmt.Sprintf("CODEX_HOME=%q %q app-server", codexHome, codexBin))

	cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
		{id: "prj_example", workflow: workflow},
	})

	stdout, _, err := executeHubRunnerLogin(t, t.Context(), nil, "--status", "--config", cfgPath)
	if err != nil {
		t.Fatalf("--status error = %v", err)
	}
	for _, want := range []string{
		"agy-worker", agyHome, "signed_in", "agy@example.com",
		"codex-worker", codexHome, "signed_out",
		"claude-worker", claudeHome, "claude@example.com",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("--status output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "disabled-codex") {
		t.Fatalf("--status should not include disabled backends:\n%s", stdout)
	}

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if strings.Contains(logText, "CMD=logout") || strings.Contains(logText, "CMD=auth login") || strings.Contains(logText, "CMD=login\n") || strings.Contains(logText, "CMD=login HOME=") {
		t.Fatalf("--status must not run login or logout:\n%s", logText)
	}
}

func TestHubRunnerLoginAmbiguityAndDeduplication(t *testing.T) {
	root := t.TempDir()
	personalHome := filepath.Join(root, "home")
	agyHomeA := filepath.Join(root, "agy-a")
	agyHomeB := filepath.Join(root, "agy-b")
	for _, dir := range []string{personalHome, agyHomeA, agyHomeB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	logFile := filepath.Join(root, "invocations.log")
	t.Setenv("HOME", personalHome)
	t.Setenv("FAKE_LOG", logFile)
	t.Setenv("DETENT_SERVICE_MANAGER", "test")

	agyBin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
	wfA := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-a\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", agyBin, agyHomeA)
	wfB := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-b\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", agyBin, agyHomeB)
	wfAShared := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-a-copy\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", agyBin, agyHomeA)

	t.Run("provider name matching different identities lists IDs and homes", func(t *testing.T) {
		cfgPath := setupLoginRunnerConfig(t, t.TempDir(), []loginTestProjectSpec{
			{id: "prj_a", workflow: wfA},
			{id: "prj_b", workflow: wfB},
		})
		_, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--config", cfgPath)
		if err == nil {
			t.Fatal("expected ambiguity error")
		}
		for _, want := range []string{"agy-a", agyHomeA, "agy-b", agyHomeB, "backend ID"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ambiguity error = %q, want substring %q", err.Error(), want)
			}
		}
		if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
			t.Fatalf("no login should start on ambiguous backend, log exists")
		}

		if _, _, err := executeHubRunnerLogin(t, t.Context(), nil, "agy-b", "--config", cfgPath); err != nil {
			t.Fatalf("explicit backend ID login failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(agyHomeB, "agy-auth-state")); err != nil {
			t.Fatalf("expected agy-b auth state: %v", err)
		}
	})

	t.Run("multiple projects sharing one provider identity count as one", func(t *testing.T) {
		cfgPath := setupLoginRunnerConfig(t, t.TempDir(), []loginTestProjectSpec{
			{id: "prj_a", workflow: wfA},
			{id: "prj_a_shared", workflow: wfAShared},
		})
		if _, _, err := executeHubRunnerLogin(t, t.Context(), nil, "antigravity", "--config", cfgPath); err != nil {
			t.Fatalf("shared provider identity should count as one, got error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(agyHomeA, "agy-auth-state")); err != nil {
			t.Fatalf("expected shared agy-a auth state: %v", err)
		}
	})
}

func TestHubRunnerLoginErrors(t *testing.T) {
	root := t.TempDir()
	personalHome := filepath.Join(root, "home")
	if err := os.MkdirAll(personalHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", personalHome)

	agyBin := writeExecutableScript(t, root, "fake-agy", fakeAgyScript)
	wfValid := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n---\nRun.\n", agyBin)
	wfMissingBin := "---\nagents:\n  backends:\n    - id: missing-agy\n      kind: antigravity\n      command: /nonexistent/detent-missing-agy-binary\n---\nRun.\n"

	tests := []struct {
		name     string
		target   string
		projects []loginTestProjectSpec
		wantErr  string
	}{
		{
			name:   "unknown backend",
			target: "nonexistent",
			projects: []loginTestProjectSpec{
				{id: "prj_valid", workflow: wfValid},
			},
			wantErr: "not configured",
		},
		{
			name:   "unconfigured provider",
			target: "claude",
			projects: []loginTestProjectSpec{
				{id: "prj_valid", workflow: wfValid},
			},
			wantErr: "not configured",
		},
		{
			name:   "missing provider binary",
			target: "missing-agy",
			projects: []loginTestProjectSpec{
				{id: "prj_missing_bin", workflow: wfMissingBin},
			},
			wantErr: "missing",
		},
		{
			name:   "unavailable project configuration",
			target: "antigravity",
			projects: []loginTestProjectSpec{
				{id: "prj_bad_cfg", skipCommit: true},
			},
			wantErr: "configuration is unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgPath := setupLoginRunnerConfig(t, t.TempDir(), tt.projects)
			_, _, err := executeHubRunnerLogin(t, t.Context(), nil, tt.target, "--config", cfgPath)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestHubRunnerLoginInteractiveInputAndInterruption(t *testing.T) {
	t.Run("interactive input reaches provider process", func(t *testing.T) {
		root := t.TempDir()
		personalHome := filepath.Join(root, "home")
		agyHome := filepath.Join(root, "agy-home")
		for _, dir := range []string{personalHome, agyHome} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		receivedFile := filepath.Join(root, "received-code")
		t.Setenv("HOME", personalHome)
		t.Setenv("RECEIVED_FILE", receivedFile)

		script := `#!/bin/sh
set -eu
case "$1" in
  login)
    IFS= read -r code
    printf '%s' "$code" > "$RECEIVED_FILE"
    printf 'ok' > "$HOME/agy-auth-state"
    exit 0
    ;;
  models)
    [ -f "$HOME/agy-auth-state" ] && exit 0
    printf 'not signed in\n' >&2
    exit 1
    ;;
esac
exit 1
`
		bin := writeExecutableScript(t, root, "interactive-agy", script)
		wf := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", bin, agyHome)
		cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
			{id: "prj_example", workflow: wf},
		})

		_, _, err := executeHubRunnerLogin(t, t.Context(), strings.NewReader("auth-code-12345\n"), "antigravity", "--config", cfgPath)
		if err != nil {
			t.Fatalf("interactive login error = %v", err)
		}
		got, err := os.ReadFile(receivedFile)
		if err != nil {
			t.Fatalf("ReadFile(received-code) error = %v", err)
		}
		if string(got) != "auth-code-12345" {
			t.Fatalf("provider received %q, want %q", string(got), "auth-code-12345")
		}
	})

	t.Run("interrupting command leaves no provider process running", func(t *testing.T) {
		root := t.TempDir()
		personalHome := filepath.Join(root, "home")
		agyHome := filepath.Join(root, "agy-home")
		for _, dir := range []string{personalHome, agyHome} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		pidFile := filepath.Join(root, "provider.pid")
		childPIDFile := filepath.Join(root, "child.pid")
		readyFile := filepath.Join(root, "ready")
		t.Setenv("HOME", personalHome)
		t.Setenv("PID_FILE", pidFile)
		t.Setenv("CHILD_PID_FILE", childPIDFile)
		t.Setenv("READY_FILE", readyFile)

		script := `#!/bin/sh
set -eu
case "$1" in
  login)
    printf '%s' "$$" > "$PID_FILE"
    sleep 60 &
    printf '%s' "$!" > "$CHILD_PID_FILE"
    printf 'ready' > "$READY_FILE"
    wait
    exit 0
    ;;
  models)
    printf 'not signed in\n' >&2
    exit 1
    ;;
esac
exit 1
`
		bin := writeExecutableScript(t, root, "hanging-agy", script)
		wf := fmt.Sprintf("---\nagents:\n  backends:\n    - id: agy-worker\n      kind: antigravity\n      command: %q\n      options:\n        home: %q\n---\nRun.\n", bin, agyHome)
		cfgPath := setupLoginRunnerConfig(t, root, []loginTestProjectSpec{
			{id: "prj_example", workflow: wf},
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, _, err := executeHubRunnerLogin(t, ctx, nil, "antigravity", "--config", cfgPath)
			done <- err
		}()

		testenv.WaitUntil(t, t.Context(), func() error {
			select {
			case err := <-done:
				t.Fatalf("login exited before provider was ready: %v", err)
			default:
			}
			_, err := os.Stat(readyFile)
			return err
		})
		cancel()

		err := <-done
		if err == nil {
			t.Fatal("expected error after interrupting login")
		}

		for _, file := range []string{pidFile, childPIDFile} {
			raw, readErr := os.ReadFile(file)
			if readErr != nil {
				t.Fatalf("ReadFile(%s) error = %v", file, readErr)
			}
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr != nil {
				t.Fatalf("Atoi(%q) error = %v", string(raw), convErr)
			}
			testenv.WaitUntil(t, t.Context(), func() error {
				if syscall.Kill(pid, 0) == syscall.ESRCH {
					return nil
				}
				return fmt.Errorf("process %d is still alive", pid)
			})
		}
	})
}
