package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	status, err := b.ProviderStatus(ctx, process)
	if err != nil {
		return "unknown", err
	}
	return status.Billing, nil
}

func (b *AgentBackend) ProviderStatus(ctx context.Context, process runner.AgentProcessRequest) (runner.AgentProviderStatus, error) {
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
		return runner.AgentProviderStatus{Billing: "unknown"}, ErrNilCommand
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(ctx, cmd)
	output := newTailBuffer(16 * 1024)
	cmd.Stdout = output
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("claude authentication observation unavailable")
	}
	var status struct {
		LoggedIn     *bool  `json:"loggedIn"`
		AuthMethod   string `json:"authMethod"`
		APIKeySource string `json:"apiKeySource"`
		Email        string `json:"email"`
		OrgName      string `json:"orgName"`
	}
	if err := json.Unmarshal([]byte(output.String()), &status); err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("claude authentication observation invalid")
	}
	if status.LoggedIn == nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, nil
	}
	if !*status.LoggedIn {
		return runner.AgentProviderStatus{
			Billing:         "unknown",
			AccountIdentity: providercapacity.AccountIdentityUnauthenticated,
		}, nil
	}
	identity := providercapacity.SanitizeAccountIdentity(status.Email)
	if identity == "" {
		identity = providercapacity.SanitizeAccountIdentity(status.OrgName)
	}
	return runner.AgentProviderStatus{
		Billing:         claudeBilling(claudeEvent{APIKeySource: status.APIKeySource, AuthSource: status.AuthMethod}),
		AccountIdentity: identity,
	}, nil
}
