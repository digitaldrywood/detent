//go:build !unix

package procgroup

import (
	"context"
	"os/exec"
)

func RunInteractive(ctx context.Context, cmd *exec.Cmd) (error, error) {
	return RunOwned(ctx, cmd)
}
