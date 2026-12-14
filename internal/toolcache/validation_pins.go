package toolcache

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

const ValidationProgramMode = "validation"
const validationPinMaintenanceEnvironment = "DETENT_GO_VALIDATION_PIN_MAINTENANCE"

func WrapValidationPinMaintenance(cmd *exec.Cmd, executable string) {
	cmd.Args = append([]string{executable, ProgramArgument, ValidationProgramMode, cmd.Path}, cmd.Args...)
	cmd.Path = executable
}

func RunValidationWithPinMaintenance(args []string) (int, error) {
	if len(args) < 2 {
		return 1, errors.New("validation cache maintenance requires a command")
	}
	root, err := os.OpenRoot(os.Getenv(PinScratchEnvironment))
	if err != nil {
		return 1, fmt.Errorf("open validation pin scratch: %w", err)
	}
	scratch := trackedPinScratch{root: root, keepExports: true}
	defer func() {
		if err := scratch.close(); err != nil {
			slog.Warn("close validation pin maintenance", "error", err)
		}
	}()
	cmd := &exec.Cmd{Path: args[0], Args: args[1:], Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{validationPinMaintenanceEnvironment: "1"}})
	if err := procgroup.Start(cmd); err != nil {
		return 1, fmt.Errorf("start validation under cache maintenance: %w", err)
	}
	wait := make(chan error, 1)
	go func() { wait <- procgroup.Wait(cmd) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-wait:
			if err == nil {
				return 0, nil
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return 128 + int(status.Signal()), nil
				}
				return exit.ExitCode(), nil
			}
			return 1, err
		case <-tick.C:
			if err := scratch.retire(); err != nil {
				slog.Warn("retire abandoned validation build pins", "error", err)
			}
		}
	}
}
