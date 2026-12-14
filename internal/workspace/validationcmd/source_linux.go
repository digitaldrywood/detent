package validationcmd

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/scratchbudget"
)

func stagingSourceLimit(ctx context.Context, path string, bytes uint64) (gitexec.ValidationSourceLimit, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(path, &stats); err != nil {
		return gitexec.ValidationSourceLimit{}, err
	}
	inodes := stats.Ffree / 8
	if reservation, ok := ctx.Value(validationScratchKey{}).(validationScratchReservation); ok {
		dataLimit, inodeLimit := scratchbudget.FilesystemLimits(reservation.bytes)
		bytes, inodes = min(bytes, dataLimit), min(inodes, inodeLimit)
	}
	return gitexec.ValidationSourceLimit{Bytes: bytes, Inodes: inodes}, nil
}
