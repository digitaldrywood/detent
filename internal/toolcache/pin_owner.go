package toolcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/procstart"
)

const processPins = ".detent-process-pins"

func currentPinOwner() string {
	producer := os.Getppid()
	start, err := procstart.Identity(producer)
	if err != nil {
		return ""
	}
	caller, args := processInvocation(producer)
	if len(args) < 2 || filepath.Base(args[0]) != "go" {
		return ""
	}
	args = args[1:]
	if args[0] == "-C" && len(args) > 2 {
		args = args[2:]
	} else if strings.HasPrefix(args[0], "-C=") && len(args) > 1 {
		args = args[1:]
	}
	matched, err := procstart.Matches(producer, start)
	if err != nil || !matched {
		return ""
	}
	switch args[0] {
	case "list":
		if caller <= 1 {
			return ""
		}
		callerStart, err := procstart.Identity(caller)
		if err != nil {
			return ""
		}
		return processPinName(caller, callerStart)
	case "build", "test", "run", "install", "vet":
		return processPinName(producer, start)
	default:
		return ""
	}
}

func processPinName(pid int, start string) string {
	return fmt.Sprintf("%d-%x", pid, sha256.Sum256([]byte(start)))
}

func openProcessPins(cache *os.Root, owner string) (*os.Root, error) {
	if err := cache.Mkdir(processPins, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := cache.Lstat(processPins)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("cache process pin root must be a directory")
	}
	path := filepath.Join(processPins, owner)
	if err := cache.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err = cache.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("process cache pins must be a directory")
	}
	return cache.OpenRoot(path)
}

func retireProcessPins(ctx context.Context, cache *os.Root) (resultErr error) {
	info, err := cache.Lstat(processPins)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("cache process pin root must be a directory")
	}
	owners, err := cache.Open(processPins)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, owners.Close()) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := owners.ReadDir(128)
		for _, entry := range entries {
			name := entry.Name()
			pidText, digest, ok := strings.Cut(name, "-")
			pid, pidErr := strconv.Atoi(pidText)
			identity, digestErr := hex.DecodeString(digest)
			if !entry.IsDir() || !ok || pidErr != nil || pid <= 1 || digestErr != nil || len(identity) != sha256.Size {
				continue
			}
			start, inspectErr := procstart.Identity(pid)
			if !errors.Is(inspectErr, procstart.ErrNotRunning) && (inspectErr != nil || name == processPinName(pid, start)) {
				continue
			}
			if err := cache.RemoveAll(filepath.Join(processPins, name)); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
