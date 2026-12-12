package codexprofile

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"

	"github.com/digitaldrywood/detent/internal/codex"
	"github.com/digitaldrywood/detent/internal/hub"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/project"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

type ServiceCommand = codexServiceCommand

func PrepareCommandForRuntime(command string) (ServiceCommand, error) {
	return prepareCodexCommandForRuntime(command)
}

func PrepareCommandForRuntimeContext(ctx context.Context, command string) (ServiceCommand, error) {
	return prepareCodexCommandForRuntimeContext(ctx, command)
}

func PrepareLegacyRollout(ctx context.Context, profile, threadID string) error {
	return prepareLegacyCodexRollout(ctx, profile, threadID)
}

func ReplaceCodexHomeAssignment(command string, profileHome string) string {
	return replaceCodexHomeAssignment(command, profileHome)
}

func CredentialPath(
	command string,
	lookupEnv func(string) (string, bool),
	userHomeDir func() (string, error),
) (string, error) {
	return codexCredentialPath(command, lookupEnv, userHomeDir)
}

func StartBackendCredentialWatchers(
	ctx context.Context,
	registry *project.Registry,
	events *hub.Hub[project.Event],
	logger *slog.Logger,
) <-chan struct{} {
	return startBackendCredentialWatchers(ctx, registry, events, logger)
}

func NewTransportFactory(
	command string,
	shell string,
	buildCmd func(context.Context, string, string) *exec.Cmd,
	prepare func(string) (ServiceCommand, error),
) (*codex.LocalTransportFactory, ServiceCommand, error) {
	return NewTransportFactoryContext(context.Background(), command, shell, buildCmd, func(_ context.Context, cmd string) (ServiceCommand, error) {
		return prepare(cmd)
	})
}

func NewTransportFactoryContext(
	ctx context.Context,
	command string,
	shell string,
	buildCmd func(context.Context, string, string) *exec.Cmd,
	prepare func(context.Context, string) (ServiceCommand, error),
) (*codex.LocalTransportFactory, ServiceCommand, error) {
	if buildCmd == nil {
		buildCmd = commandshell.Command
	}
	serviceCommand, err := prepare(ctx, command)
	if err != nil {
		return nil, ServiceCommand{}, fmt.Errorf("prepare Codex service profile: %w", err)
	}
	factory, err := codex.NewLocalTransportFactory(func(ctx context.Context) *exec.Cmd {
		cmd := buildCmd(ctx, serviceCommand.Command, shell)
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: serviceCommand.Environment})
		return cmd
	}, codex.WithLaunchPreparation(func(launchCtx context.Context) error {
		if _, err := prepare(launchCtx, command); err != nil {
			return fmt.Errorf("prepare Codex worker profile: %w", err)
		}
		return nil
	}))
	if err != nil {
		return nil, ServiceCommand{}, fmt.Errorf("create codex transport factory: %w", err)
	}
	return factory, serviceCommand, nil
}
