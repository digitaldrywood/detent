package scratchvol

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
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
	ImageName       = ".detent-scratch.dmg"
	MountName       = "v"
	MaxBytes        = 4 << 30
	maxMountEntries = 4096
)

var (
	RunImageCommand    = imageCommand
	LookupDeviceImages = lookupDeviceImages
	reapMountHolders   = terminateMountHolders
	listMountHolders   = listMountHolderPIDs
	terminateProcess   = procgroup.Terminate
	inspectHolderPID   = inspectMountHolder
	mountTableLimit    = maxMountEntries
	getMountTable      = unix.Getfsstat
)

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

type detachFailures struct {
	images map[string]struct{}
	mounts map[string]struct{}
}

func newDetachFailures() *detachFailures {
	return &detachFailures{
		images: make(map[string]struct{}),
		mounts: make(map[string]struct{}),
	}
}

func (f *detachFailures) addImage(imagePath string) {
	if imagePath == "" {
		return
	}
	f.images[imagePath] = struct{}{}
	f.addMount(filepath.Join(filepath.Dir(imagePath), MountName))
}

func (f *detachFailures) addMount(mountPath string) {
	if mountPath == "" {
		return
	}
	if canonical, err := workpath.CanonicalExistingPath(mountPath); err == nil {
		mountPath = canonical
	} else {
		mountPath = filepath.Clean(mountPath)
	}
	f.mounts[mountPath] = struct{}{}
}

func (f *detachFailures) clear() {
	clear(f.images)
	clear(f.mounts)
}

func (f *detachFailures) empty() bool {
	return len(f.images) == 0 && len(f.mounts) == 0
}

func (f *detachFailures) containsMountOrAncestor(target string) bool {
	return withinAnyMount(f.mounts, target)
}

func withinAnyMount(mounts map[string]struct{}, target string) bool {
	for mount := range mounts {
		if workpath.PathWithin(mount, target) {
			return true
		}
	}
	return false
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
	failures := newDetachFailures()
	cleanupErr := detachWithFailures(ctx, root, failures)
	if cleanupErr != nil && failures.empty() {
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
		fullPath := filepath.Join(root, filepath.FromSlash(rel))
		if entry.IsDir() {
			if _, skip := failures.mounts[fullPath]; skip {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Name() != ImageName {
			return nil
		}
		if _, skip := failures.images[fullPath]; skip {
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

func detachWithFailures(ctx context.Context, root string, failures *detachFailures) error {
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
		Images []attachedImage `json:"images"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("read attached scratch volumes: %w", err)
	}
	if failures == nil {
		failures = newDetachFailures()
	}
	var detachErrors error
	knownForeignMounts := make(map[string]struct{})
	knownForeignDevices := make(map[string]struct{})
	var ownedImages []attachedImage
	for _, image := range result.Images {
		if filepath.Base(image.Path) != ImageName || !workpath.PathWithin(root, image.Path) {
			for _, entity := range image.Entities {
				if entity.Mount != "" {
					knownForeignMounts[entity.Mount] = struct{}{}
					if workpath.PathWithin(root, entity.Mount) {
						failures.addMount(entity.Mount)
					}
				}
				if entity.Device != "" {
					knownForeignDevices[entity.Device] = struct{}{}
				}
			}
			continue
		}
		ownedImages = append(ownedImages, image)
	}
	slices.SortFunc(ownedImages, func(a, b attachedImage) int {
		if c := cmp.Compare(len(a.Path), len(b.Path)); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	enclosingErr, abort := resolveEnclosingMounts(ctx, root, ownedImages, knownForeignMounts, knownForeignDevices, failures)
	detachErrors = errors.Join(detachErrors, enclosingErr)
	if abort {
		return detachErrors
	}
	for _, image := range ownedImages {
		recordImageFailure := func() {
			failures.addImage(image.Path)
			for _, entity := range image.Entities {
				if entity.Mount != "" {
					failures.addMount(entity.Mount)
				}
			}
		}
		underForeignOrFailed := withinAnyMount(knownForeignMounts, image.Path) || failures.containsMountOrAncestor(image.Path)
		if !underForeignOrFailed {
			for _, entity := range image.Entities {
				if _, foreign := knownForeignDevices[entity.Device]; foreign {
					underForeignOrFailed = true
					break
				}
				if entity.Mount != "" && (withinAnyMount(knownForeignMounts, entity.Mount) || failures.containsMountOrAncestor(entity.Mount)) {
					underForeignOrFailed = true
					break
				}
			}
		}
		if underForeignOrFailed {
			recordImageFailure()
			detachErrors = errors.Join(detachErrors, errors.New("attached scratch image is beneath a foreign or failed mount"))
			continue
		}
		if err := validateBacking(image.Path); err != nil {
			recordImageFailure()
			detachErrors = errors.Join(detachErrors, err)
			continue
		}
		if len(image.Entities) == 0 || !validDisk(image.Entities[0].Device) {
			recordImageFailure()
			detachErrors = errors.Join(detachErrors, errors.New("attached scratch image has no valid disk identity"))
			continue
		}
		parent, outsideMount := filepath.Dir(image.Path), false
		for _, entity := range image.Entities {
			if entity.Mount != "" && entity.Mount != filepath.Join(parent, MountName) {
				recordImageFailure()
				detachErrors = errors.Join(detachErrors, errors.New("attached scratch image mounted outside its owned directory"))
				outsideMount = true
				break
			}
		}
		if !outsideMount {
			if err := detachTarget(ctx, root, image.Path, image.Entities[0].Device); err != nil {
				recordImageFailure()
				detachErrors = errors.Join(detachErrors, err)
			}
		}
	}
	allMounts, overflow, err := listMountsWithin(root, false)
	if err != nil || overflow {
		failures.clear()
		if err == nil {
			err = errors.New("verify scratch mounts: mount table truncated")
		}
		return errors.Join(detachErrors, err)
	}
	slices.SortFunc(allMounts, func(a, b mountedVolume) int {
		if c := cmp.Compare(len(a.Mount), len(b.Mount)); c != 0 {
			return c
		}
		return cmp.Compare(a.Mount, b.Mount)
	})
	var mounts []mountedVolume
	for _, mount := range allMounts {
		if filepath.Base(mount.Mount) != MountName {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addMount(mount.Mount)
			continue
		}
		mounts = append(mounts, mount)
	}
	var remaining []mountedVolume
	for _, mount := range mounts {
		imagePath := filepath.Join(filepath.Dir(mount.Mount), ImageName)
		if _, skip := failures.images[imagePath]; skip {
			failures.addMount(mount.Mount)
			continue
		}
		if withinAnyMount(knownForeignMounts, mount.Mount) {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			detachErrors = errors.Join(detachErrors, errors.New("remaining scratch mount belongs to another disk image"))
			continue
		}
		if _, foreign := knownForeignDevices[mount.Device]; foreign {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			detachErrors = errors.Join(detachErrors, errors.New("remaining scratch mount belongs to another disk image"))
			continue
		}
		if failures.containsMountOrAncestor(mount.Mount) {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			continue
		}
		remaining = append(remaining, mount)
	}
	if len(remaining) == 0 {
		return detachErrors
	}
	registry, lookupErr := LookupDeviceImages(ctx)
	if lookupErr != nil {
		for _, mount := range remaining {
			failures.addImage(filepath.Join(filepath.Dir(mount.Mount), ImageName))
			failures.addMount(mount.Mount)
		}
		return errors.Join(detachErrors, fmt.Errorf("verify scratch mount ownership: %w", lookupErr))
	}
	for _, mount := range remaining {
		imagePath := filepath.Join(filepath.Dir(mount.Mount), ImageName)
		if failures.containsMountOrAncestor(mount.Mount) {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			continue
		}
		if err := validateBacking(imagePath); err != nil {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			detachErrors = errors.Join(detachErrors, err)
			continue
		}
		ownerPath, ok := registry.Devices[mount.Device]
		if !ok {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			detachErrors = errors.Join(detachErrors, errors.New("remaining scratch mount ownership is uncertain"))
			continue
		}
		canonicalOwner, err := workpath.CanonicalExistingPath(ownerPath)
		if err != nil || canonicalOwner != imagePath {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			detachErrors = errors.Join(detachErrors, errors.Join(err, errors.New("remaining scratch mount does not belong to its owned image")))
			continue
		}
		if err := detachTarget(ctx, root, imagePath, mount.Mount); err != nil {
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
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

func detachTarget(ctx context.Context, root, imagePath, target string) error {
	detachCtx, detachCancel := context.WithTimeout(ctx, 10*time.Second)
	_, detachErr := RunImageCommand(detachCtx, nil, "detach", "-quiet", target)
	detachCancel()
	if detachErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("detach scratch volume: %w", detachErr)
	}
	reapMountHolders(ctx, root, filepath.Join(filepath.Dir(imagePath), MountName))
	_, forceErr := RunImageCommand(ctx, nil, "detach", "-force", "-quiet", target)
	if forceErr == nil {
		return nil
	}
	if ctx.Err() == nil && targetAlreadyDetached(ctx, root, imagePath, target) {
		return nil
	}
	return fmt.Errorf("detach scratch volume: %w", errors.Join(detachErr, forceErr))
}

func terminateMountHolders(ctx context.Context, root, mountPoint string) {
	if mountPoint == "" || mountPoint == "/" || !workpath.PathWithin(root, mountPoint) {
		return
	}
	mounts, overflow, err := listMounts(root)
	if err != nil || overflow {
		return
	}
	mounted := false
	for _, mount := range mounts {
		if mount.Mount == mountPoint {
			mounted = true
			break
		}
	}
	if !mounted {
		return
	}
	reapCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	pids := listMountHolders(reapCtx, mountPoint)
	if len(pids) == 0 {
		return
	}
	selfPID := os.Getpid()
	selfPPID := os.Getppid()
	selfPGID, _ := syscall.Getpgid(selfPID)
	selfUID := os.Getuid()
	seenPIDs := make(map[int]struct{}, len(pids))
	seenGroups := make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		if reapCtx.Err() != nil {
			return
		}
		if pid <= 1 || pid == selfPID || pid == selfPPID {
			continue
		}
		if _, dup := seenPIDs[pid]; dup {
			continue
		}
		seenPIDs[pid] = struct{}{}
		identity, uid, ppid, err := inspectHolderPID(pid)
		if err != nil || uid != selfUID || ppid != 1 || identity.GroupID <= 1 || identity.GroupID == selfPGID || identity.PID != identity.GroupID {
			continue
		}
		if reapCtx.Err() != nil {
			return
		}
		if _, dup := seenGroups[identity.GroupID]; dup {
			continue
		}
		seenGroups[identity.GroupID] = struct{}{}
		termCtx, termCancel := context.WithTimeout(context.WithoutCancel(reapCtx), time.Second)
		_, _ = terminateProcess(termCtx, identity, procgroup.DefaultTerminationGrace)
		termCancel()
	}
}

func inspectMountHolder(pid int) (procgroup.Identity, int, int, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return procgroup.Identity{}, 0, 0, err
	}
	if int(info.Proc.P_pid) != pid {
		return procgroup.Identity{}, 0, 0, procgroup.ErrProcessNotRunning
	}
	identity := procgroup.Identity{
		PID:       pid,
		GroupID:   int(info.Eproc.Pgid),
		StartedAt: time.Unix(info.Proc.P_starttime.Sec, int64(info.Proc.P_starttime.Usec)*int64(time.Microsecond)).UTC(),
	}
	return identity, int(info.Eproc.Pcred.P_ruid), int(info.Eproc.Ppid), nil
}

func listMountHolderPIDs(ctx context.Context, mountPoint string) []int {
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-t", "-l", "-n", "-P", "--", mountPoint)
	cmd.Stderr = io.Discard
	var output commandOutput
	cmd.Stdout = &output
	_, _ = procgroup.RunOwned(ctx, cmd)
	return parseHolderPIDs(output.buffer.String())
}

func parseHolderPIDs(raw string) []int {
	var pids []int
	for line := range strings.SplitSeq(raw, "\n") {
		field := strings.TrimSpace(line)
		if field == "" {
			continue
		}
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 1 {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

func targetAlreadyDetached(ctx context.Context, root, imagePath, target string) bool {
	mounts, overflow, err := listMounts(root)
	if err != nil || overflow {
		return false
	}
	mountPoint := filepath.Join(filepath.Dir(imagePath), MountName)
	for _, mount := range mounts {
		if mount.Mount == mountPoint || mount.Mount == target || mount.Device == target {
			return false
		}
	}
	registry, err := LookupDeviceImages(ctx)
	if err != nil {
		return false
	}
	if _, attached := registry.Devices[target]; attached {
		return false
	}
	for ownerPath := range registry.Images {
		if imagePathMatches(imagePath, ownerPath) {
			return false
		}
	}
	for _, ownerPath := range registry.Devices {
		if imagePathMatches(imagePath, ownerPath) {
			return false
		}
	}
	return true
}

func imagePathMatches(imagePath, ownerPath string) bool {
	if ownerPath == imagePath {
		return true
	}
	canonical, err := workpath.CanonicalExistingPath(ownerPath)
	return err == nil && canonical == imagePath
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

func HasMountedVolume(root string) (bool, error) {
	if strings.TrimSpace(root) == "" {
		return false, nil
	}
	root, err := workpath.CanonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	rootInfo, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	parentInfo, err := os.Lstat(filepath.Dir(root))
	if err != nil {
		return true, err
	}
	if rootStat, ok := rootInfo.Sys().(*syscall.Stat_t); ok {
		if parentStat, ok := parentInfo.Sys().(*syscall.Stat_t); ok && rootStat.Dev != parentStat.Dev {
			return true, nil
		}
	}
	mounts, overflow, err := listMountsWithin(root, false)
	if err != nil || overflow {
		return true, err
	}
	return len(mounts) > 0, nil
}

type attachedEntity struct {
	Device string `json:"dev-entry"`
	Mount  string `json:"mount-point"`
}

type attachedImage struct {
	Path     string           `json:"image-path"`
	Entities []attachedEntity `json:"system-entities"`
}

func resolveEnclosingMounts(ctx context.Context, root string, ownedImages []attachedImage, knownForeignMounts, knownForeignDevices map[string]struct{}, failures *detachFailures) (error, bool) {
	if len(ownedImages) == 0 {
		return nil, false
	}
	mounts, overflow, err := listMountsWithin(root, false)
	if err != nil || overflow {
		failures.clear()
		if err == nil {
			err = errors.New("verify scratch mounts: mount table truncated")
		}
		return err, true
	}
	slices.SortFunc(mounts, func(a, b mountedVolume) int {
		if c := cmp.Compare(len(a.Mount), len(b.Mount)); c != 0 {
			return c
		}
		return cmp.Compare(a.Mount, b.Mount)
	})
	var toVerify []mountedVolume
	for _, mount := range mounts {
		if !mountEnclosesOwnedImage(mount.Mount, ownedImages) {
			continue
		}
		if _, foreign := knownForeignDevices[mount.Device]; foreign || withinAnyMount(knownForeignMounts, mount.Mount) || filepath.Base(mount.Mount) != MountName {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addMount(mount.Mount)
			continue
		}
		if ownedImageHasMount(ownedImages, mount) {
			continue
		}
		toVerify = append(toVerify, mount)
	}
	if len(toVerify) == 0 {
		return nil, false
	}
	registry, lookupErr := LookupDeviceImages(ctx)
	if lookupErr != nil {
		for _, mount := range toVerify {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addImage(filepath.Join(filepath.Dir(mount.Mount), ImageName))
			failures.addMount(mount.Mount)
		}
		return fmt.Errorf("verify scratch mount ownership: %w", lookupErr), false
	}
	var verifyErrors error
	for _, mount := range toVerify {
		imagePath := filepath.Join(filepath.Dir(mount.Mount), ImageName)
		if withinAnyMount(knownForeignMounts, mount.Mount) || failures.containsMountOrAncestor(mount.Mount) {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			continue
		}
		if err := validateBacking(imagePath); err != nil {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			verifyErrors = errors.Join(verifyErrors, err)
			continue
		}
		ownerPath, ok := registry.Devices[mount.Device]
		if !ok {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			verifyErrors = errors.Join(verifyErrors, errors.New("remaining scratch mount ownership is uncertain"))
			continue
		}
		canonicalOwner, err := workpath.CanonicalExistingPath(ownerPath)
		if err != nil || canonicalOwner != imagePath {
			knownForeignMounts[mount.Mount] = struct{}{}
			failures.addImage(imagePath)
			failures.addMount(mount.Mount)
			verifyErrors = errors.Join(verifyErrors, errors.Join(err, errors.New("remaining scratch mount does not belong to its owned image")))
		}
	}
	return verifyErrors, false
}

func mountEnclosesOwnedImage(mountPath string, images []attachedImage) bool {
	for _, image := range images {
		if workpath.PathWithin(mountPath, image.Path) {
			return true
		}
		for _, entity := range image.Entities {
			if entity.Mount != "" && entity.Mount != mountPath && workpath.PathWithin(mountPath, entity.Mount) {
				return true
			}
		}
	}
	return false
}

func ownedImageHasMount(images []attachedImage, mount mountedVolume) bool {
	for _, image := range images {
		if filepath.Join(filepath.Dir(image.Path), MountName) != mount.Mount {
			continue
		}
		for _, entity := range image.Entities {
			if entity.Mount == mount.Mount && entity.Device == mount.Device {
				return true
			}
		}
	}
	return false
}

type mountedVolume struct {
	Mount  string
	Device string
}

func listMounts(root string) ([]mountedVolume, bool, error) {
	return listMountsWithin(root, true)
}

func listMountsWithin(root string, scratchOnly bool) ([]mountedVolume, bool, error) {
	mounts := make([]unix.Statfs_t, mountTableLimit)
	listed, err := getMountTable(mounts, unix.MNT_NOWAIT)
	if err != nil {
		return nil, false, fmt.Errorf("list scratch mounts: %w", err)
	}
	if listed >= len(mounts) {
		return nil, true, nil
	}
	var matched []mountedVolume
	for _, mount := range mounts[:listed] {
		mountPath := unix.ByteSliceToString(mount.Mntonname[:])
		if !workpath.PathWithin(root, mountPath) {
			continue
		}
		if scratchOnly {
			if filepath.Base(mountPath) != MountName {
				continue
			}
		} else if mountPath == root {
			continue
		}
		matched = append(matched, mountedVolume{
			Mount:  mountPath,
			Device: unix.ByteSliceToString(mount.Mntfromname[:]),
		})
	}
	return matched, false, nil
}

type DeviceImageRegistry struct {
	Devices map[string]string
	Images  map[string]struct{}
}

func lookupDeviceImages(ctx context.Context) (DeviceImageRegistry, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-c", "IOHDIXHDDrive", "-l", "-a")
	cmd.Stderr = io.Discard
	output := commandOutput{limit: 8 << 20}
	cmd.Stdout = &output
	runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
	if err := errors.Join(runErr, cleanupErr); err != nil {
		return DeviceImageRegistry{}, err
	}
	return parseIOKitDeviceImages(output.buffer.Bytes())
}

func parseIOKitDeviceImages(plist []byte) (DeviceImageRegistry, error) {
	registry := DeviceImageRegistry{
		Devices: make(map[string]string),
		Images:  make(map[string]struct{}),
	}
	if len(bytes.TrimSpace(plist)) == 0 {
		return registry, nil
	}
	dec := xml.NewDecoder(bytes.NewReader(plist))
	dictDepth := 0
	var currentKey, imagePath string
	var bsdNames []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return registry, nil
		}
		if err != nil {
			return DeviceImageRegistry{}, fmt.Errorf("decode disk image registry: %w", err)
		}
		switch item := tok.(type) {
		case xml.StartElement:
			switch item.Name.Local {
			case "dict":
				dictDepth++
				currentKey = ""
				if dictDepth == 1 {
					imagePath = ""
					bsdNames = nil
				}
			case "key":
				var key string
				if err := dec.DecodeElement(&key, &item); err != nil {
					return DeviceImageRegistry{}, fmt.Errorf("decode disk image registry key: %w", err)
				}
				currentKey = key
			case "data":
				if dictDepth == 1 && currentKey == "image-path" {
					var encoded string
					if err := dec.DecodeElement(&encoded, &item); err != nil {
						return DeviceImageRegistry{}, fmt.Errorf("decode disk image path: %w", err)
					}
					raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
					if err != nil {
						return DeviceImageRegistry{}, fmt.Errorf("decode disk image path bytes: %w", err)
					}
					imagePath = strings.TrimRight(string(raw), "\x00")
				}
				currentKey = ""
			case "string":
				switch {
				case dictDepth == 1 && currentKey == "image-path":
					var pathValue string
					if err := dec.DecodeElement(&pathValue, &item); err != nil {
						return DeviceImageRegistry{}, fmt.Errorf("decode disk image path string: %w", err)
					}
					imagePath = pathValue
				case dictDepth >= 1 && currentKey == "BSD Name":
					var bsd string
					if err := dec.DecodeElement(&bsd, &item); err != nil {
						return DeviceImageRegistry{}, fmt.Errorf("decode disk image device name: %w", err)
					}
					if bsd != "" {
						bsdNames = append(bsdNames, bsd)
					}
				}
				currentKey = ""
			default:
				currentKey = ""
			}
		case xml.EndElement:
			if item.Name.Local == "dict" {
				if dictDepth == 1 {
					if imagePath != "" {
						registry.Images[imagePath] = struct{}{}
						for _, bsd := range bsdNames {
							registry.Devices["/dev/"+bsd] = imagePath
						}
					}
					imagePath = ""
					bsdNames = nil
				}
				if dictDepth > 0 {
					dictDepth--
				}
				currentKey = ""
			}
		}
	}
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

type commandOutput struct {
	buffer bytes.Buffer
	limit  int
}

func (o *commandOutput) Write(p []byte) (int, error) {
	limit := o.limit
	if limit <= 0 {
		limit = 1 << 20
	}
	if len(p) > limit-o.buffer.Len() {
		return 0, errors.New("scratch image tool output exceeds its limit")
	}
	return o.buffer.Write(p)
}
