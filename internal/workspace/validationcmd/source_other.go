//go:build !linux

package validationcmd

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func stagingSourceLimit(_ context.Context, _ string, bytes uint64) (gitexec.ValidationSourceLimit, error) {
	return gitexec.ValidationSourceLimit{Bytes: bytes, Inodes: ^uint64(0)}, nil
}
