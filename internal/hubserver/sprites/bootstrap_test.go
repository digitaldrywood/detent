package sprites

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSpritePoolBootstrapShell(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, setup     string
		installer, want int
	}{
		{"blank", "", 0, 0},
		{"whitespace", " \n\t", 0, 0},
		{"carriage return", " \r\n\t", 0, 0},
		{"no-op", ":", 0, 0},
		{"customer command", "printf 'customer-secret\\n'; touch \"$HOME/customer-ran\"", 0, 0},
		{"customer failure", "printf 'customer-secret\\n'; exit 23", 0, 23},
		{"installer failure", ":", 100, 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			installer := filepath.Join(root, "installer")
			if err := os.WriteFile(installer, []byte("cat >/dev/null\nprintf 'Installing PostgreSQL client 18.6\\n'\nif [[ "+strconv.Itoa(test.installer)+" != 0 ]]; then printf \"E: Version 'installer-secret' for 'postgresql-client-17' was not found\\n\" >&2; fi\nprintf 'Authorization: Bearer provider-secret\\n' >&2\nexit "+strconv.Itoa(test.installer)+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			curl := "#!/usr/bin/env bash\nwhile [[ $1 != --output ]]; do shift; done\ncp -- \"$FIXTURE_INSTALLER\" \"$2\"\n"
			if err := os.WriteFile(filepath.Join(root, "curl"), []byte(curl), 0700); err != nil {
				t.Fatal(err)
			}
			script := BootstrapScript("org_example", "https://example.com", test.setup, "enrollment-secret", "v0.1.0")
			cmd := exec.CommandContext(t.Context(), "bash", "-s")
			cmd.Env = append(os.Environ(), "HOME="+root, "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"), "FIXTURE_INSTALLER="+installer)
			cmd.Stdin = strings.NewReader(script)
			output, err := cmd.CombinedOutput()
			status := 0
			if err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				status = exit.ExitCode()
			}
			if status != test.want {
				t.Fatalf("exit=%d, want=%d; output=%s", status, test.want, output)
			}
			if strings.Contains(string(output), "customer-secret") || strings.Contains(string(output), "enrollment-secret") {
				t.Fatal("bootstrap exposed sensitive input")
			}
			if strings.Contains(string(output), "Runner bootstrap completed") != (test.want == 0) {
				t.Fatalf("incorrect completion: %s", output)
			}
			_, markerErr := os.Stat(filepath.Join(root, "customer-ran"))
			if (markerErr == nil) != (test.name == "customer command") {
				t.Fatalf("customer command did not retain its behavior: %v", markerErr)
			}
			var log strings.Builder
			for _, line := range strings.Split(string(output), "\n") {
				if safe := BootstrapDiagnostic(line); safe != "" {
					log.WriteString(safe + "\n")
				}
			}
			for _, secret := range []string{"customer-secret", "enrollment-secret", "installer-secret", "provider-secret"} {
				if strings.Contains(log.String(), secret) {
					t.Fatal("sensitive marker reached returned bootstrap logs")
				}
			}
			if test.installer != 0 && !strings.Contains(log.String(), "Runner installer: APT requested package version unavailable") {
				t.Fatalf("installer stderr diagnostic discarded: %s", log.String())
			}
			t.Logf("exit=%d; retained stdout/stderr after allowlisting:\n%s", status, log.String())
		})
	}
}

func TestSpritePoolForkBootstrapShell(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localWork := filepath.Join(t.TempDir(), "local-work")

	staleFiles := []string{
		filepath.Join(root, ".config", "detent-runner", "identity.json"),
		filepath.Join(root, ".config", "detent-runner", "global.yaml"),
		filepath.Join(root, ".config", "detent-runner", "detent.log"),
		filepath.Join(root, ".local", "lib", "detent-sprite-runner", "start"),
		filepath.Join(root, ".ssh", "detent_signing_ed25519"),
		filepath.Join(root, ".ssh", "detent_signing_ed25519.pub"),
		filepath.Join(root, "detent-runner", "prj_stale", ".detent", "workspaces", "stale-wt", "dirty.txt"),
		filepath.Join(localWork, "prj_stale", ".detent", "workspaces", "stale-wt", "dirty.txt"),
	}
	for _, path := range staleFiles {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("inherited-template-state"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	preservedAuth := []string{
		filepath.Join(root, ".config", "gh", "hosts.yml"),
		filepath.Join(root, ".claude", "credentials.json"),
		filepath.Join(root, ".codex", "auth.json"),
		filepath.Join(root, ".ssh", "id_manual"),
	}
	for _, path := range preservedAuth {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("operator-login"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	stopMarker := filepath.Join(root, "sprite-env-stopped")
	spriteEnv := "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" > " + ShellQuote(stopMarker) + "\n"
	if err := os.WriteFile(filepath.Join(root, "sprite-env"), []byte(spriteEnv), 0700); err != nil {
		t.Fatal(err)
	}

	installer := filepath.Join(root, "installer")
	installerScript := `#!/usr/bin/env bash
set -euo pipefail
IFS= read -r cmd
if [[ -e "$HOME/.config/detent-runner/identity.json" || -e "$HOME/.config/detent-runner/global.yaml" ]]; then
  printf 'inherited runner identity was not removed before installer ran\n' >&2
  exit 91
fi
if [[ -e "$HOME/detent-runner/prj_stale" || -e "$DETENT_LOCAL_WORKSPACE_ROOT/prj_stale" ]]; then
  printf 'stale worktrees were not cleared before installer ran\n' >&2
  exit 92
fi
if [[ "$cmd" != "enrollment-secret" ]]; then
  printf 'unexpected enrollment command\n' >&2
  exit 93
fi
`
	if err := os.WriteFile(installer, []byte(installerScript), 0700); err != nil {
		t.Fatal(err)
	}
	curl := "#!/usr/bin/env bash\nwhile [[ $1 != --output ]]; do shift; done\ncp -- \"$FIXTURE_INSTALLER\" \"$2\"\n"
	if err := os.WriteFile(filepath.Join(root, "curl"), []byte(curl), 0700); err != nil {
		t.Fatal(err)
	}

	script := ForkBootstrapScript("org_example", "https://example.com", "", "enrollment-secret", "v0.1.0")
	cmd := exec.CommandContext(t.Context(), "bash", "-s")
	cmd.Env = append(os.Environ(),
		"HOME="+root,
		"PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FIXTURE_INSTALLER="+installer,
		"DETENT_LOCAL_WORKSPACE_ROOT="+localWork,
	)
	cmd.Stdin = strings.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fork bootstrap failed: %v\noutput=%s", err, output)
	}
	if strings.Contains(string(output), "enrollment-secret") {
		t.Fatal("fork bootstrap exposed enrollment secret")
	}
	for _, path := range staleFiles {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale template file %s still exists (err=%v)", path, err)
		}
	}
	for _, path := range preservedAuth {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "operator-login" {
			t.Fatalf("preserved auth file %s lost or modified: %q err=%v", path, string(data), err)
		}
	}
	stopped, err := os.ReadFile(stopMarker)
	if err != nil || !strings.Contains(string(stopped), "/v1/services/detent-runner/stop") {
		t.Fatalf("expected sprite-env stop call, got %q err=%v", string(stopped), err)
	}
	var log strings.Builder
	for _, line := range strings.Split(string(output), "\n") {
		if safe := BootstrapDiagnostic(line); safe != "" {
			log.WriteString(safe + "\n")
		}
	}
	for _, want := range []string{"Inherited runner identity reset started", "Inherited runner identity reset completed", "Runner bootstrap completed"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("diagnostic log missing %q:\n%s", want, log.String())
		}
	}
}
