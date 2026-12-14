package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

var _ runner.AgentBillingProvider = (*AgentBackend)(nil)
var _ runner.AgentAccountProvider = (*AgentBackend)(nil)

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	info, err := b.AccountInfo(ctx, process)
	return info.Billing, err
}

func (b *AgentBackend) AccountInfo(ctx context.Context, process runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if b.options.CommandFactoryWithArgs != nil {
		cmd = b.options.CommandFactoryWithArgs(ctx, []string{"auth", "status"})
	} else {
		cmd = b.options.CommandFactory(ctx)
		if cmd != nil {
			cmd.Args = append(cmd.Args, "auth", "status")
		}
	}
	if cmd == nil {
		return runner.AgentAccountInfo{Billing: "unknown", AccountState: "unknown"}, ErrNilCommand
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(ctx, cmd)
	output := newTailBuffer(16 * 1024)
	cmd.Stdout = output
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		return runner.AgentAccountInfo{Billing: "unknown", AccountState: "unknown"}, fmt.Errorf("claude authentication observation unavailable: %w", err)
	}
	var status struct {
		LoggedIn     *bool  `json:"loggedIn"`
		AuthMethod   string `json:"authMethod"`
		APIKeySource string `json:"apiKeySource"`
		Email        string `json:"email"`
	}
	if err := json.Unmarshal([]byte(output.String()), &status); err != nil {
		return runner.AgentAccountInfo{Billing: "unknown", AccountState: "unknown"}, errors.New("claude authentication observation invalid")
	}
	if status.LoggedIn == nil {
		return runner.AgentAccountInfo{Billing: "unknown", AccountState: "unknown"}, nil
	}
	if !*status.LoggedIn {
		return runner.AgentAccountInfo{Billing: "unknown", AccountState: "signed_out", AccountKnown: true}, nil
	}
	label := strings.TrimSpace(status.Email)
	if !providercapacity.ValidAccountEmail(label) {
		label = ""
	}
	return runner.AgentAccountInfo{
		Billing:       claudeBilling(claudeEvent{APIKeySource: status.APIKeySource, AuthSource: status.AuthMethod}),
		AccountLabel:  label,
		AccountState:  "signed_in",
		AccountKnown:  true,
		Authenticated: true,
	}, nil
}
