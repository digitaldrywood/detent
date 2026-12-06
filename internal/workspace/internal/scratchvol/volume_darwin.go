package scratchvol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

const (
	ImageName = ".detent-scratch.dmg"
	MountName = "v"
	MaxBytes  = 4 << 30
)

var RunImageCommand = imageCommand

func Prepare(ctx context.Context, root, scratch string, size uint64) (_ string, err error) {
	defer func() {
		if err == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, Cleanup(cleanupCtx, scratch))
	}()
	lockFD, err := unix.Open(filepath.Join(root, ".detent-volume-allocation"), unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return "", fmt.Errorf("open scratch volume allocation lock: %w", err)
	}
	lock := os.NewFile(uintptr(lockFD), "scratch volume allocation")
	err = func() (err error) {
		defer func() { err = errors.Join(err, lock.Close()) }()
		info, err := lock.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("scratch volume allocation lock must be a regular file")
		}
		if err := lockAllocation(ctx, lockFD); err != nil {
			return fmt.Errorf("reserve scratch volume allocation: %w", err)
		}
		return allocate(ctx, scratch, size)
	}()
	if err != nil {
		return "", err
	}
	mount := filepath.Join(scratch, MountName)
	if err := os.Mkdir(mount, 0o700); err != nil {
		return "", fmt.Errorf("prepare scratch volume mountpoint: %w", err)
	}
	attachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	if _, err := RunImageCommand(attachCtx, nil, "attach", "-quiet", "-nobrowse", "-noautoopen", "-noautofsck",
		"-mount", "required", "-mountpoint", mount, filepath.Join(scratch, ImageName)); err != nil {
		return "", fmt.Errorf("mount validation scratch volume: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	capacity, err := toolcache.CapacityBytes(mount)
	if err != nil || capacity == 0 || capacity > size {
		return "", errors.Join(err, errors.New("scratch volume did not mount within its allocation"))
	}
	return mount, nil
}

func lockAllocation(ctx context.Context, fd int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func allocate(ctx context.Context, scratch string, size uint64) error {
	const sectorBytes = 512
	if size == 0 || size%sectorBytes != 0 || size > MaxBytes {
		return errors.New("invalid scratch volume size")
	}
	free, err := toolcache.FreeBytes(scratch)
	if err != nil {
		return fmt.Errorf("inspect scratch volume free capacity: %w", err)
	}
	total, err := toolcache.CapacityBytes(scratch)
	if err != nil {
		return fmt.Errorf("inspect scratch volume capacity: %w", err)
	}
	reserve := uint64(toolcache.Policy{}.NormalizedForCapacity(total).MaxBytes)
	if free < reserve || (free-reserve)/2 < size {
		return errors.New("insufficient storage above the runner reserve for a scratch volume")
	}
	image := filepath.Join(scratch, ImageName)
	if _, err := RunImageCommand(ctx, nil, "create", "-quiet", "-sectors", strconv.FormatUint(size/sectorBytes, 10),
		"-type", "UDIF", "-fs", "Case-sensitive APFS", "-nospotlight", "-volname", "Detent Scratch", image); err != nil {
		return fmt.Errorf("allocate validation scratch volume: %w", err)
	}
	info, err := os.Lstat(image)
	if err != nil {
		return fmt.Errorf("inspect scratch volume allocation: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Size() != int64(size) || stat.Blocks < int64(size/sectorBytes) {
		return errors.New("scratch volume backing file is not fully allocated")
	}
	return nil
}

func Cleanup(ctx context.Context, root string) (err error) {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	root, err = workpath.CanonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	failed := make(map[string]struct{})
	cleanupErr := detachWithFailures(ctx, root, failed)
	if cleanupErr != nil && len(failed) == 0 {
		return cleanupErr
	}
	dir, openErr := os.OpenRoot(root)
	if errors.Is(openErr, os.ErrNotExist) {
		return cleanupErr
	}
	if openErr != nil {
		return errors.Join(cleanupErr, openErr)
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	walkErr := fs.WalkDir(dir.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != ImageName {
			return nil
		}
		if _, skip := failed[filepath.Join(root, filepath.FromSlash(rel))]; skip {
			return nil
		}
		info, lstatErr := dir.Lstat(rel)
		if errors.Is(lstatErr, os.ErrNotExist) {
			return nil
		}
		if lstatErr != nil {
			cleanupErr = errors.Join(cleanupErr, lstatErr)
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if removeErr := dir.Remove(rel); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, removeErr)
		}
		mount := path.Join(path.Dir(rel), MountName)
		if removeErr := dir.Remove(mount); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && !errors.Is(removeErr, syscall.ENOTEMPTY) {
			cleanupErr = errors.Join(cleanupErr, removeErr)
		}
		return nil
	})
	return errors.Join(cleanupErr, walkErr)
}

func Detach(ctx context.Context, root string) error {
	return detachWithFailures(ctx, root, nil)
}

func detachWithFailures(ctx context.Context, root string, failed map[string]struct{}) error {
	root, err := workpath.CanonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	inspect, err := HasVolume(root)
	if err != nil || !inspect {
		return err
	}
	data, err := RunImageCommand(ctx, nil, "info", "-plist")
	if err != nil {
		return fmt.Errorf("inspect attached scratch volumes: %w", err)
	}
	data, err = RunImageCommand(ctx, data)
	if err != nil {
		return fmt.Errorf("decode attached scratch volumes: %w", err)
	}
	var result struct {
		Images []struct {
			Path     string `json:"image-path"`
			Entities []struct {
				Device string `json:"dev-entry"`
				Mount  string `json:"mount-point"`
			} `json:"system-entities"`
		} `json:"images"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("read attached scratch volumes: %w", err)
	}
	if failed == nil {
		failed = make(map[string]struct{})
	}
	var detachErrors error
	for _, image := range result.Images {
		if filepath.Base(image.Path) != ImageName || !workpath.PathWithin(root, image.Path) {
			continue
		}
		if err := validateBacking(image.Path); err != nil {
			failed[image.Path] = struct{}{}
			detachErrors = errors.Join(detachErrors, err)
			continue
		}
		if len(image.Entities) == 0 || !validDisk(image.Entities[0].Device) {
			failed[image.Path] = struct{}{}
			detachErrors = errors.Join(detachErrors, errors.New("attached scratch image has no valid disk identity"))
			continue
		}
		parent, outsideMount := filepath.Dir(image.Path), false
		for _, entity := range image.Entities {
			if entity.Mount != "" && entity.Mount != filepath.Join(parent, MountName) {
				failed[image.Path] = struct{}{}
				detachErrors = errors.Join(detachErrors, errors.New("attached scratch image mounted outside its owned directory"))
				outsideMount = true
				break
			}
		}
		if !outsideMount {
			if err := detachTarget(ctx, image.Entities[0].Device); err != nil {
				failed[image.Path] = struct{}{}
				detachErrors = errors.Join(detachErrors, err)
			}
		}
	}
	mounts, overflow, err := listMounts(root)
	if err != nil || overflow {
		clear(failed)
		if err == nil {
			err = errors.New("verify scratch mounts: mount table truncated")
		}
		return errors.Join(detachErrors, err)
	}
	for _, mount := range mounts {
		imagePath := filepath.Join(filepath.Dir(mount), ImageName)
		if _, skip := failed[imagePath]; skip {
			continue
		}
		if err := validateBacking(imagePath); err != nil {
			failed[imagePath] = struct{}{}
			detachErrors = errors.Join(detachErrors, err)
			continue
		}
		if err := detachTarget(ctx, mount); err != nil {
			failed[imagePath] = struct{}{}
			detachErrors = errors.Join(detachErrors, err)
		}
	}
	return detachErrors
}

func validateBacking(imagePath string) error {
	parent := filepath.Dir(imagePath)
	if canonical, err := filepath.EvalSymlinks(parent); err != nil || canonical != parent {
		return errors.Join(err, errors.New("attached scratch image parent changed"))
	}
	if info, err := os.Lstat(imagePath); err != nil || !info.Mode().IsRegular() {
		return errors.Join(err, errors.New("attached scratch image backing file changed"))
	}
	return nil
}

func detachTarget(ctx context.Context, target string) error {
	detachCtx, detachCancel := context.WithTimeout(ctx, 10*time.Second)
	_, detachErr := RunImageCommand(detachCtx, nil, "detach", "-quiet", target)
	detachCancel()
	if detachErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("detach scratch volume: %w", detachErr)
	}
	if _, forceErr := RunImageCommand(ctx, nil, "detach", "-force", "-quiet", target); forceErr != nil {
		return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, forceErr))
	}
	return nil
}

func HasVolume(root string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(root, ImageName)); !errors.Is(err, os.ErrNotExist) {
		return err == nil, err
	}
	if strings.HasSuffix(filepath.Base(root), "-execution") {
		return true, nil
	}
	mounts, overflow, err := listMounts(root)
	return overflow || len(mounts) > 0, err
}

func listMounts(root string) ([]string, bool, error) {
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, false, fmt.Errorf("count scratch mounts: %w", err)
	}
	if count >= 4096 {
		return nil, true, nil
	}
	mounts := make([]unix.Statfs_t, count+1)
	listed, err := unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil {
		return nil, false, fmt.Errorf("list scratch mounts: %w", err)
	}
	if listed >= len(mounts) {
		return nil, true, nil
	}
	var matched []string
	for _, mount := range mounts[:listed] {
		if mountPath := unix.ByteSliceToString(mount.Mntonname[:]); filepath.Base(mountPath) == MountName && workpath.PathWithin(root, mountPath) {
			matched = append(matched, mountPath)
		}
	}
	return matched, false, nil
}

func validDisk(device string) bool {
	number, ok := strings.CutPrefix(device, "/dev/disk")
	_, err := strconv.ParseUint(number, 10, 32)
	return ok && err == nil
}

func imageCommand(ctx context.Context, plist []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if len(args) != 0 {
		cmd = exec.CommandContext(ctx, "/usr/bin/hdiutil")
		cmd.Args = append(cmd.Args, args...)
	} else {
		cmd = exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", "-")
		cmd.Stdin = bytes.NewReader(plist)
	}
	cmd.Stderr = io.Discard
	var output commandOutput
	cmd.Stdout = &output
	runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
	return output.buffer.Bytes(), errors.Join(runErr, cleanupErr)
}

type commandOutput struct{ buffer bytes.Buffer }

func (o *commandOutput) Write(p []byte) (int, error) {
	const limit = 1 << 20
	if len(p) > limit-o.buffer.Len() {
		return 0, errors.New("scratch image tool output exceeds its limit")
	}
	return o.buffer.Write(p)
}
