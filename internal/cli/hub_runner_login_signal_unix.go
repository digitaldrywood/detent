//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func loginSignalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}
