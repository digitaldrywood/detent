package toolcache

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/procstart"
)

func buildOwnsPins() bool {
	pid := os.Getppid()
	start, err := procstart.Identity(pid)
	if err != nil {
		return false
	}
	args := processInvocation(pid)
	if len(args) < 2 || filepath.Base(args[0]) != "go" {
		return false
	}
	args = args[1:]
	if args[0] == "-C" && len(args) > 2 {
		args = args[2:]
	} else if strings.HasPrefix(args[0], "-C=") && len(args) > 1 {
		args = args[1:]
	}
	switch args[0] {
	case "build", "test", "run", "install", "vet":
		matched, err := procstart.Matches(pid, start)
		return err == nil && matched && os.Getppid() == pid
	default:
		return false
	}
}
