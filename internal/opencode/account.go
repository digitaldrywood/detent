package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

const (
	accountProbeTimeout   = 10 * time.Second
	accountProbeMaxOutput = 16 * 1024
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

	cmd := b.options.CommandFactory(probeCtx, []string{"--standalone", "auth", "list", "--format", "json"})
	if cmd == nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode command factory returned nil")
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(probeCtx, cmd)
	output := &boundedOutput{limit: accountProbeMaxOutput}
	cmd.Stdout = output
	if err := commandshell.RunCommand(probeCtx, cmd); err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode authentication observation unavailable")
	}
	return parseOpenCodeAuthList(output.Bytes(), b.options.Provider)
}

type openCodeAuthEntry struct {
	Provider   string `json:"provider"`
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Type       string `json:"type"`
	AuthType   string `json:"authType"`
	Method     string `json:"method"`
	Email      string `json:"email"`
	Account    string `json:"account"`
}

func (e openCodeAuthEntry) providerKey() string {
	for _, raw := range []string{e.Provider, e.ProviderID, e.ID} {
		if normalized := strings.ToLower(strings.TrimSpace(raw)); normalized != "" {
			return normalized
		}
	}
	return ""
}

func (e openCodeAuthEntry) accountLabel() string {
	for _, candidate := range []string{e.Email, e.Account} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && providercapacity.ValidAccountLabel(candidate) {
			return candidate
		}
	}
	return ""
}

func parseOpenCodeAuthList(raw []byte, configuredProvider string) (runner.AgentAccountInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode authentication observation invalid")
	}
	var entries []openCodeAuthEntry
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode authentication observation invalid")
		}
	case '{':
		var mapped map[string]openCodeAuthEntry
		if err := json.Unmarshal(trimmed, &mapped); err != nil {
			return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode authentication observation invalid")
		}
		keys := make([]string, 0, len(mapped))
		for key := range mapped {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		entries = make([]openCodeAuthEntry, 0, len(keys))
		for _, key := range keys {
			entry := mapped[key]
			if entry.providerKey() == "" {
				entry.Provider = key
			}
			entries = append(entries, entry)
		}
	default:
		return runner.AgentAccountInfo{Billing: "unknown"}, errors.New("opencode authentication observation invalid")
	}
	if len(entries) == 0 {
		return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, nil
	}
	targetProvider := strings.ToLower(strings.TrimSpace(configuredProvider))
	var matched []openCodeAuthEntry
	if targetProvider != "" {
		for _, entry := range entries {
			if entry.providerKey() == targetProvider {
				matched = append(matched, entry)
			}
		}
	} else {
		matched = entries
	}
	if len(matched) == 0 {
		return runner.AgentAccountInfo{
			Billing:      "unknown",
			AccountKnown: true,
		}, nil
	}
	if len(matched) > 1 {
		authenticated := false
		for _, entry := range matched {
			if openCodeEntryBilling(entry) != "unknown" || entry.accountLabel() != "" {
				authenticated = true
				break
			}
		}
		return runner.AgentAccountInfo{
			Billing:       "unknown",
			AccountKnown:  true,
			Authenticated: authenticated,
		}, nil
	}
	selected := matched[0]
	billing := openCodeEntryBilling(selected)
	label := selected.accountLabel()
	return runner.AgentAccountInfo{
		Billing:       billing,
		AccountLabel:  label,
		AccountKnown:  true,
		Authenticated: billing != "unknown" || label != "",
	}, nil
}

func openCodeEntryBilling(entry openCodeAuthEntry) string {
	for _, raw := range []string{entry.Type, entry.AuthType, entry.Method} {
		normalized := strings.ToLower(strings.TrimSpace(raw))
		switch normalized {
		case "api", "api_key", "apikey", "key":
			return "api_key"
		case "oauth", "subscription", "account", "login":
			return "subscription"
		}
	}
	return "unknown"
}

type boundedOutput struct {
	limit int
	buf   bytes.Buffer
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedOutput) Bytes() []byte {
	return b.buf.Bytes()
}
