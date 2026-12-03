//go:build !darwin && !linux

package validationcmd

import (
	"context"
	"os/exec"

	"github.com/digitaldrywood/detent/internal/isolation"
)

func buildCacheSandbox(context.Context, *exec.Cmd, []buildCacheBoundary, []string, []string, string, string) (func() error, error) {
	return nil, isolation.ErrSandboxUnavailable
}
