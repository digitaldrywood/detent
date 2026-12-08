package workspace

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
)

const scratchVolumeImage = ".detent-scratch.dmg"
const scratchVolumeMount = "v"
const scratchVolumeBytes = 4 << 30

func PrepareIsolatedScratchVolume(ctx context.Context, root, scratch string) (string, error) {
	return prepareIsolatedScratchVolume(ctx, root, scratch, scratchVolumeBytes)
}

func prepareIsolatedScratchVolume(ctx context.Context, root, scratch string, size uint64) (_ string, err error) {
	scratch, err = validateWorkspacePath(root, scratch)
	if err != nil {
		return "", err
	}
	defer func() {
		if err == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, CleanupScratchVolumes(cleanupCtx, scratch))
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
		if err := lockScratchAllocation(ctx, lockFD); err != nil {
			return fmt.Errorf("reserve scratch volume allocation: %w", err)
		}
		return allocateScratchVolume(ctx, scratch, size)
	}()
	if err != nil {
		return "", err
	}
	mount := filepath.Join(scratch, scratchVolumeMount)
	if err := os.Mkdir(mount, 0o700); err != nil {
		return "", fmt.Errorf("prepare scratch volume mountpoint: %w", err)
	}
	attachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	if _, err := scratchImageCommand(attachCtx, nil, "attach", "-quiet", "-nobrowse", "-noautoopen", "-noautofsck",
		"-mount", "required", "-mountpoint", mount, filepath.Join(scratch, scratchVolumeImage)); err != nil {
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

func lockScratchAllocation(ctx context.Context, fd int) error {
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

func allocateScratchVolume(ctx context.Context, scratch string, size uint64) error {
	const sectorBytes = 512
	if size == 0 || size%sectorBytes != 0 || size > scratchVolumeBytes {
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
	image := filepath.Join(scratch, scratchVolumeImage)
	if _, err := scratchImageCommand(ctx, nil, "create", "-quiet", "-sectors", strconv.FormatUint(size/sectorBytes, 10),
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

func CleanupScratchVolumes(ctx context.Context, root string) (err error) {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	root, err = canonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	failed := make(map[string]struct{})
	cleanupErr := detachScratchVolumesWithFailures(ctx, root, failed)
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
		if entry.IsDir() || entry.Name() != scratchVolumeImage {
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
		mount := path.Join(path.Dir(rel), scratchVolumeMount)
		if removeErr := dir.Remove(mount); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && !errors.Is(removeErr, syscall.ENOTEMPTY) {
			cleanupErr = errors.Join(cleanupErr, removeErr)
		}
		return nil
	})
	return errors.Join(cleanupErr, walkErr)
}

func detachScratchVolumes(ctx context.Context, root string) error {
	return detachScratchVolumesWithFailures(ctx, root, nil)
}

type attachedScratchImage struct {
	Path     string `json:"image-path"`
	Entities []struct {
		Device string `json:"dev-entry"`
		Mount  string `json:"mount-point"`
	} `json:"system-entities"`
}

func listAttachedScratchImages(ctx context.Context) ([]attachedScratchImage, error) {
	data, err := scratchImageCommand(ctx, nil, "info", "-plist")
	if err != nil {
		return nil, fmt.Errorf("inspect attached scratch volumes: %w", err)
	}
	data, err = scratchImageCommand(ctx, data)
	if err != nil {
		return nil, fmt.Errorf("decode attached scratch volumes: %w", err)
	}
	var result struct {
		Images []attachedScratchImage `json:"images"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("read attached scratch volumes: %w", err)
	}
	return result.Images, nil
}

func findAttachedScratchImage(ctx context.Context, imagePath string) (attachedScratchImage, bool, error) {
	images, err := listAttachedScratchImages(ctx)
	if err != nil {
		return attachedScratchImage{}, false, err
	}
	for _, image := range images {
		if image.Path == imagePath {
			return image, true, nil
		}
	}
	return attachedScratchImage{}, false, nil
}

func validateAttachedScratchImage(image attachedScratchImage) (string, error) {
	parent := filepath.Dir(image.Path)
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil || canonical != parent {
		return "", errors.Join(err, errors.New("attached scratch image parent changed"))
	}
	info, err := os.Lstat(image.Path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.Join(err, errors.New("attached scratch image backing file changed"))
	}
	if len(image.Entities) == 0 || !validScratchDisk(image.Entities[0].Device) {
		return "", errors.New("attached scratch image has no valid disk identity")
	}
	for _, entity := range image.Entities {
		if entity.Mount != "" && entity.Mount != filepath.Join(parent, scratchVolumeMount) {
			return "", errors.New("attached scratch image mounted outside its owned directory")
		}
	}
	return image.Entities[0].Device, nil
}

func detachScratchImage(ctx context.Context, image attachedScratchImage) error {
	return detachScratchImageWithOps(
		ctx,
		image,
		func(ctx context.Context, force bool, device string) error {
			args := []string{"detach"}
			if force {
				args = append(args, "-force")
			}
			args = append(args, "-quiet", device)
			_, err := scratchImageCommand(ctx, nil, args...)
			return err
		},
		findAttachedScratchImage,
	)
}

func detachScratchImageWithOps(
	ctx context.Context,
	image attachedScratchImage,
	runDetach func(ctx context.Context, force bool, device string) error,
	findAttached func(ctx context.Context, imagePath string) (attachedScratchImage, bool, error),
) error {
	device, err := validateAttachedScratchImage(image)
	if err != nil {
		return err
	}
	detachCtx, detachCancel := context.WithTimeout(ctx, 10*time.Second)
	detachErr := runDetach(detachCtx, false, device)
	detachCancel()
	if detachErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("detach scratch volume: %w", detachErr)
	}
	current, attached, inspectErr := findAttached(ctx, image.Path)
	if inspectErr != nil {
		return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, inspectErr))
	}
	if !attached {
		return nil
	}
	forceDevice, valErr := validateAttachedScratchImage(current)
	if valErr != nil {
		return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, valErr))
	}
	forceErr := runDetach(ctx, true, forceDevice)
	if forceErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, forceErr))
	}
	_, stillAttached, verifyErr := findAttached(ctx, image.Path)
	if verifyErr == nil && !stillAttached {
		return nil
	}
	return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, forceErr, verifyErr))
}

func detachScratchVolumesWithFailures(ctx context.Context, root string, failed map[string]struct{}) error {
	root, err := canonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	inspect, err := hasScratchVolume(root)
	if err != nil || !inspect {
		return err
	}
	images, err := listAttachedScratchImages(ctx)
	if err != nil {
		return err
	}
	markFailed := func(imagePath string) {
		if failed != nil {
			failed[imagePath] = struct{}{}
		}
	}
	var detachErrors error
	for _, image := range images {
		if filepath.Base(image.Path) != scratchVolumeImage || !pathWithin(root, image.Path) {
			continue
		}
		if err := detachScratchImage(ctx, image); err != nil {
			markFailed(image.Path)
			detachErrors = errors.Join(detachErrors, err)
		}
	}
	return detachErrors
}

func hasScratchVolume(root string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(root, scratchVolumeImage)); !errors.Is(err, os.ErrNotExist) {
		return err == nil, err
	}
	if strings.HasSuffix(filepath.Base(root), "-execution") {
		return true, nil
	}
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return false, fmt.Errorf("count scratch mounts: %w", err)
	}
	if count >= 4096 {
		return true, nil
	}
	mounts := make([]unix.Statfs_t, count+1)
	listed, err := unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil {
		return false, fmt.Errorf("list scratch mounts: %w", err)
	}
	if listed >= len(mounts) {
		return true, nil
	}
	for _, mount := range mounts[:listed] {
		path := unix.ByteSliceToString(mount.Mntonname[:])
		if filepath.Base(path) == scratchVolumeMount && pathWithin(root, path) {
			return true, nil
		}
	}
	return false, nil
}

func validScratchDisk(device string) bool {
	number, ok := strings.CutPrefix(device, "/dev/disk")
	_, err := strconv.ParseUint(number, 10, 32)
	return ok && err == nil
}

func scratchImageCommand(ctx context.Context, plist []byte, args ...string) ([]byte, error) {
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
	var output scratchImageOutput
	cmd.Stdout = &output
	runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
	return output.buffer.Bytes(), errors.Join(runErr, cleanupErr)
}

type scratchImageOutput struct{ buffer bytes.Buffer }

func (o *scratchImageOutput) Write(p []byte) (int, error) {
	const limit = 1 << 20
	if len(p) > limit-o.buffer.Len() {
		return 0, errors.New("scratch image tool output exceeds its limit")
	}
	return o.buffer.Write(p)
}
