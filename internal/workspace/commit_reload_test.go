package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalGitReloadCommitPolicyIfIdle(t *testing.T) {
	home := t.TempDir()
	gitConfig := filepath.Join(home, ".gitconfig")
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	source := initSourceRepo(t)
	for _, key := range []string{"user.name", "user.email", "commit.gpgsign"} {
		_ = exec.CommandContext(t.Context(), "git", "-C", source, "config", "--local", "--unset-all", key).Run()
	}
	backend, err := NewLocalGitContext(t.Context(), LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewLocalGitContext() error = %v", err)
	}
	if report := backend.CommitReport(); report.Signing != "unsigned" {
		t.Fatalf("initial signing = %q, want unsigned", report.Signing)
	}
	if len(backend.Problems()) == 0 {
		t.Fatal("expected initial commit_signing problem")
	}

	release, err := backend.Use(t.Context(), Issue{ID: "1", Identifier: "prj_example#1"})
	if err != nil {
		t.Fatalf("Use() error = %v", err)
	}

	keyPath := filepath.Join(home, ".ssh", "detent_signing_ed25519")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", keyPath).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v (%s)", err, string(out))
	}
	for _, pair := range [][2]string{
		{"user.name", "Example Signer"},
		{"user.email", "signer@example.invalid"},
		{"gpg.format", "ssh"},
		{"user.signingkey", keyPath + ".pub"},
		{"commit.gpgsign", "true"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", "config", "--file", gitConfig, pair[0], pair[1])
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v (%s)", pair[0], err, string(out))
		}
	}

	reportWhileActive, reloaded, err := backend.ReloadCommitPolicyIfIdle(t.Context())
	if err != nil {
		t.Fatalf("ReloadCommitPolicyIfIdle(active) error = %v", err)
	}
	if reloaded || reportWhileActive.Signing != "unsigned" {
		t.Fatalf("expected active task not to reload policy, reloaded=%t signing=%q", reloaded, reportWhileActive.Signing)
	}

	release()

	reportIdle, reloaded, err := backend.ReloadCommitPolicyIfIdle(t.Context())
	if err != nil {
		t.Fatalf("ReloadCommitPolicyIfIdle(idle) error = %v", err)
	}
	if !reloaded || reportIdle.Signing != "ssh" || reportIdle.Identity.Email != "signer@example.invalid" {
		t.Fatalf("expected idle reload to apply ssh signing, reloaded=%t report=%+v", reloaded, reportIdle)
	}
	if got := backend.Problems(); len(got) != 0 {
		t.Fatalf("expected commit_signing problems cleared after idle reload, got %+v", got)
	}

	// Verify the next task uses the newly loaded SSH signing policy to produce a verified signed commit.
	info, err := backend.Create(t.Context(), Issue{ID: "2", Identifier: "prj_example#2"})
	if err != nil {
		t.Fatalf("Create() after idle reload error = %v", err)
	}
	if _, err := backend.runCommit(t.Context(), info.Path, nil, "commit", "--allow-empty", "-m", "signed after idle reload"); err != nil {
		t.Fatalf("runCommit after idle reload error = %v", err)
	}
	rawPub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	allowedSigners := filepath.Join(t.TempDir(), "allowed_signers")
	if err := os.WriteFile(allowedSigners, []byte("signer@example.invalid "+string(rawPub)), 0o600); err != nil {
		t.Fatal(err)
	}
	verifyCmd := exec.CommandContext(t.Context(), "git", "-C", info.Path, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile="+allowedSigners, "verify-commit", "HEAD")
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		t.Fatalf("verify-commit after idle reload failed: %v (%s)", err, string(out))
	}

	// A failed idle probe on an already-signed runner must not downgrade the active policy to unsigned.
	missingKey := filepath.Join(home, ".ssh", "temporarily_missing_ed25519.pub")
	if out, err := exec.CommandContext(t.Context(), "git", "config", "--file", gitConfig, "user.signingkey", missingKey).CombinedOutput(); err != nil {
		t.Fatalf("git config broken signingkey: %v (%s)", err, string(out))
	}
	reportAfterFailedProbe, reloaded, err := backend.ReloadCommitPolicyIfIdle(t.Context())
	if err != nil {
		t.Fatalf("ReloadCommitPolicyIfIdle(failed probe) error = %v", err)
	}
	if reloaded || reportAfterFailedProbe.Signing != "ssh" {
		t.Fatalf("expected failed idle probe to retain ssh signing, reloaded=%t report=%+v", reloaded, reportAfterFailedProbe)
	}
	if got := backend.CommitReport(); got.Signing != "ssh" {
		t.Fatalf("CommitReport() after failed idle probe = %+v, want ssh", got)
	}
	if got := backend.Problems(); len(got) != 0 {
		t.Fatalf("expected no commit_signing problem when signed policy is retained, got %+v", got)
	}
	if _, err := backend.runCommit(t.Context(), info.Path, nil, "commit", "--allow-empty", "-m", "still signed after failed idle probe"); err != nil {
		t.Fatalf("runCommit after failed idle probe error = %v", err)
	}
	verifyAfterFailedProbe := exec.CommandContext(t.Context(), "git", "-C", info.Path, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile="+allowedSigners, "verify-commit", "HEAD")
	if out, err := verifyAfterFailedProbe.CombinedOutput(); err != nil {
		t.Fatalf("verify-commit after failed idle probe failed: %v (%s)", err, string(out))
	}
}
