//go:build darwin

package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

func readClaudeKeychainToken(ctx context.Context, configDir string) string {
	return readClaudeKeychainTokenWith(ctx, configDir, defaultClaudeKeychainCommand)
}

func defaultClaudeKeychainCommand(ctx context.Context, service string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "security")
	cmd.Args = append(cmd.Args, "find-generic-password", "-s", service, "-w")
	return cmd
}

func readClaudeKeychainTokenWith(ctx context.Context, configDir string, makeCmd func(context.Context, string) *exec.Cmd) string {
	service := claudeKeychainService(configDir)
	cmd := makeCmd(ctx, service)
	if cmd == nil {
		return ""
	}
	procgroup.Configure(ctx, cmd)
	output := newTailBuffer(32 * 1024)
	cmd.Stdout = output
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		return ""
	}
	return parseClaudeCredentialsToken([]byte(strings.TrimSpace(output.String())))
}

func claudeKeychainService(configDir string) string {
	const base = "Claude Code-credentials"
	configDir = strings.TrimSpace(configDir)
	if configDir == "" {
		return base
	}
	home, err := os.UserHomeDir()
	if err == nil && filepath.Clean(configDir) == filepath.Clean(filepath.Join(home, ".claude")) {
		return base
	}
	sum := sha256.Sum256([]byte(configDir))
	return base + "-" + hex.EncodeToString(sum[:])[:8]
}
