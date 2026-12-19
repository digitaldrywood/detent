//go:build unix

package procgroup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func RunInteractive(ctx context.Context, cmd *exec.Cmd) (error, error) {
	restore := configureInteractiveTerminal(cmd)
	runErr, cleanupErr := RunOwned(ctx, cmd)
	if restore != nil {
		if restoreErr := restore(); restoreErr != nil && !errors.Is(restoreErr, syscall.ENOTTY) && !errors.Is(restoreErr, syscall.EBADF) {
			cleanupErr = errors.Join(cleanupErr, restoreErr)
		}
	}
	return runErr, cleanupErr
}

func configureInteractiveTerminal(cmd *exec.Cmd) func() error {
	if cmd == nil {
		return nil
	}
	file, ok := cmd.Stdin.(*os.File)
	if !ok || file == nil {
		return nil
	}
	fd := int(file.Fd())
	fgPgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || fgPgrp != syscall.Getpgrp() {
		return nil
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Foreground = true
	cmd.SysProcAttr.Ctty = fd
	return func() error {
		signal.Ignore(syscall.SIGTTOU)
		defer signal.Reset(syscall.SIGTTOU)
		return unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, fgPgrp)
	}
}
