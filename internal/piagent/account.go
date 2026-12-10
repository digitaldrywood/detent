package piagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

const (
	accountProbeTimeout = 10 * time.Second
	authFileMaxBytes    = 256 * 1024
)

var (
	_ runner.AgentBillingProvider = (*AgentBackend)(nil)
	_ runner.AgentAccountProvider = (*AgentBackend)(nil)
)

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	info, err := b.AccountInfo(ctx, process)
	return info.Billing, err
}

func (b *AgentBackend) AccountInfo(ctx context.Context, process runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, accountProbeTimeout)
	defer cancel()

	if b.options.UnknownAuthDir {
		return runner.AgentAccountInfo{Billing: "unknown"}, nil
	}

	authPath, err := b.resolveAuthPath(process)
	if err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, err
	}
	info, authenticated, err := readPiAuthFile(probeCtx, authPath, b.options.Provider)
	if err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, err
	}
	if !authenticated {
		return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, nil
	}

	cmd := b.options.CommandFactory(probeCtx, []string{"--version"})
	if cmd == nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("pi command factory returned nil")
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(probeCtx, cmd)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := commandshell.RunCommand(probeCtx, cmd); err != nil {
		if probeCtx.Err() != nil {
			return runner.AgentAccountInfo{Billing: "unknown"}, probeCtx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return runner.AgentAccountInfo{Billing: "unknown"}, exec.ErrNotFound
		}
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("pi authentication observation unavailable")
	}
	return info, nil
}

func (b *AgentBackend) resolveAuthPath(process runner.AgentProcessRequest) (string, error) {
	if dir := strings.TrimSpace(b.options.AuthDir); dir != "" {
		return filepath.Join(dir, "auth.json"), nil
	}
	if dir := strings.TrimSpace(process.Environment.Variables["PI_CODING_AGENT_DIR"]); dir != "" {
		return filepath.Join(dir, "auth.json"), nil
	}
	if dir, ok := os.LookupEnv("PI_CODING_AGENT_DIR"); ok && strings.TrimSpace(dir) != "" {
		return filepath.Join(strings.TrimSpace(dir), "auth.json"), nil
	}
	if home := strings.TrimSpace(process.Environment.Variables["HOME"]); home != "" {
		return filepath.Join(home, ".pi", "agent", "auth.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("pi auth directory unavailable")
	}
	return filepath.Join(home, ".pi", "agent", "auth.json"), nil
}

type piAuthEntry struct {
	Type    string `json:"type"`
	Access  string `json:"access"`
	Refresh string `json:"refresh"`
	Token   string `json:"token"`
	Key     string `json:"key"`
	APIKey  string `json:"apiKey"`
	Email   string `json:"email"`
	Account string `json:"account"`
}

func (e piAuthEntry) billingBasis() string {
	switch strings.ToLower(strings.TrimSpace(e.Type)) {
	case "oauth", "subscription", "account", "login":
		if strings.TrimSpace(e.Access) != "" || strings.TrimSpace(e.Refresh) != "" || strings.TrimSpace(e.Token) != "" {
			return "subscription"
		}
	case "api", "api_key", "apikey", "key":
		if strings.TrimSpace(e.Key) != "" || strings.TrimSpace(e.APIKey) != "" {
			return "api_key"
		}
	}
	return "unknown"
}

func (e piAuthEntry) accountLabel() string {
	for _, candidate := range []string{e.Email, e.Account} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && providercapacity.ValidAccountLabel(candidate) {
			return candidate
		}
	}
	return ""
}

func readPiAuthFile(ctx context.Context, path, configuredProvider string) (runner.AgentAccountInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, false, err
	}
	file, err := openRegularAuthFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, false, nil
		}
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation unavailable")
	}
	raw, readErr := readBoundedFile(ctx, file, authFileMaxBytes+1)
	closeErr := file.Close()
	if readErr != nil {
		if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return runner.AgentAccountInfo{Billing: "unknown"}, false, readErr
		}
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation unavailable")
	}
	if closeErr != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation unavailable")
	}
	if len(raw) > authFileMaxBytes {
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation invalid")
	}
	return parsePiAuthJSON(raw, configuredProvider)
}

func readBoundedFile(ctx context.Context, file *os.File, limit int) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok {
		if err := file.SetReadDeadline(deadline); err != nil && !errors.Is(err, os.ErrNoDeadline) {
			return nil, err
		}
	}
	var out []byte
	buf := make([]byte, 4096)
	for len(out) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		toRead := min(len(buf), limit-len(out))
		n, err := file.Read(buf[:toRead])
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
	}
	return out, nil
}

func parsePiAuthJSON(raw []byte, configuredProvider string) (runner.AgentAccountInfo, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation invalid")
	}
	var mapped map[string]piAuthEntry
	if err := json.Unmarshal(trimmed, &mapped); err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, false, errors.New("pi authentication observation invalid")
	}
	if len(mapped) == 0 {
		return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, false, nil
	}
	keys := make([]string, 0, len(mapped))
	for key := range mapped {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	targetProvider := strings.ToLower(strings.TrimSpace(configuredProvider))
	var matched []piAuthEntry
	if targetProvider != "" {
		for _, key := range keys {
			if strings.ToLower(strings.TrimSpace(key)) == targetProvider {
				matched = append(matched, mapped[key])
			}
		}
	} else {
		for _, key := range keys {
			matched = append(matched, mapped[key])
		}
	}
	var valid []piAuthEntry
	for _, entry := range matched {
		if entry.billingBasis() != "unknown" {
			valid = append(valid, entry)
		}
	}
	if len(valid) == 0 {
		return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, false, nil
	}
	if len(valid) > 1 {
		return runner.AgentAccountInfo{
			Billing:       "unknown",
			AccountKnown:  true,
			Authenticated: true,
		}, true, nil
	}
	selected := valid[0]
	return runner.AgentAccountInfo{
		Billing:       selected.billingBasis(),
		AccountLabel:  selected.accountLabel(),
		AccountKnown:  true,
		Authenticated: true,
	}, true, nil
}
