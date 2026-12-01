package workspace

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"

	"github.com/digitaldrywood/detent/internal/workspace/scratchbudget"
)

func ConfigureIsolatedWorkerScratch(cmd *exec.Cmd, root, scratch string) (func() error, error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	if !filepath.IsAbs(scratch) || filepath.Clean(scratch) != scratch || filepath.Dir(scratch) == scratch {
		return nil, errors.New("isolated worker scratch requires a dedicated absolute path")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, fmt.Errorf("locate worker scratch sandbox: %w", err)
	}
	reservation, bytes, err := scratchbudget.Reserve(root, false)
	if err != nil {
		return nil, fmt.Errorf("reserve Linux worker scratch memory: %w", err)
	}
	fd := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, reservation)
	scratchbudget.MountCommand(cmd, bwrap, scratch, fd, bytes, false)
	return reservation.Close, nil
}
