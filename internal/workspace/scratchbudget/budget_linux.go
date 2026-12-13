package scratchbudget

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	slotsPerClass = 4
	mib           = 1 << 20
	inodeMemory   = 4096
)

var ErrCapacity = errors.New("runner Linux scratch memory budget is in use")

func FilesystemLimits(budget uint64) (uint64, uint64) {
	inodes := min(262144, budget/(4*inodeMemory))
	dataBytes := (budget - inodes*inodeMemory) / inodeMemory * inodeMemory
	return dataBytes, inodes
}

func MountCommand(cmd *exec.Cmd, bwrap, mountpoint string, fd int, budget uint64, validation bool) {
	dataBytes, inodes := FilesystemLimits(budget)
	mode := "0700"
	args := []string{bwrap, "--unshare-user", "--die-with-parent", "--sync-fd", strconv.Itoa(fd), "--bind", "/", "/", "--cap-drop", "ALL",
		"--cap-add", "CAP_SYS_ADMIN", "--cap-add", "CAP_SETPCAP"}
	if validation {
		mode = "1777"
		args = append(args, "--unshare-net", "--new-session", "--dev-bind", "/dev", "/dev", "--cap-add", "CAP_SETFCAP")
	}
	options := fmt.Sprintf("size=%d,nr_inodes=%d,mode=%s,nosuid,nodev", dataBytes, inodes, mode)
	const mountScratch = `set -eu
/bin/mount -t tmpfs -o "$2" tmpfs "$1"
validation=$3
shift 3
if [ "$validation" = true ] && [ "$(/usr/bin/id -u)" = 0 ]; then
    exec "$@"
fi
exec /usr/bin/setpriv --bounding-set=-all --inh-caps=-all --ambient-caps=-all --no-new-privs -- "$@"`
	cmd.Args = append(append(args, "--", "/bin/sh", "-c", mountScratch,
		"detent-scratch", mountpoint, options, strconv.FormatBool(validation), cmd.Path), cmd.Args[1:]...)
	cmd.Path = bwrap
}

func Reserve(root string, validation bool) (*os.File, uint64, error) {
	if _, _, err := validationMemoryParent(validation); err != nil {
		return nil, 0, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, 0, fmt.Errorf("open Linux scratch budget root: %w", err)
	}
	lease, bytes, reserveErr := reserve(dir, validation, hostMemory)
	if closeErr := dir.Close(); closeErr != nil {
		if lease != nil {
			closeErr = errors.Join(closeErr, lease.Close())
		}
		return nil, 0, errors.Join(reserveErr, closeErr)
	}
	return lease, bytes, reserveErr
}

func reserve(dir *os.Root, validation bool, observe func() (total, available uint64, err error)) (lease *os.File, capacity uint64, err error) {
	guard, err := lock(dir, ".scratch-memory-admission", unix.LOCK_EX)
	if err != nil {
		return nil, 0, err
	}
	var selected *os.File
	defer func() {
		err = errors.Join(err, guard.Close())
		if err != nil && selected != nil {
			err = errors.Join(err, selected.Close())
			lease, capacity = nil, 0
		}
	}()
	total, available, err := observe()
	if err != nil {
		return nil, 0, err
	}
	mountBytes := min(4<<30, total/(4*2*slotsPerClass)/mib*mib)
	if mountBytes < 64*mib {
		return nil, 0, ErrCapacity
	}
	var active uint64
	for i := range 2 * slotsPerClass {
		slot, lockErr := lock(dir, ".scratch-memory-"+strconv.Itoa(i), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(lockErr, ErrCapacity) {
			active++
			continue
		}
		if lockErr != nil {
			return nil, 0, lockErr
		}
		if selected == nil && (i >= slotsPerClass) == validation {
			selected = slot
		} else if closeErr := slot.Close(); closeErr != nil {
			return nil, 0, closeErr
		}
	}
	if selected == nil || available < (active+1)*mountBytes {
		return nil, 0, ErrCapacity
	}
	return selected, mountBytes, nil
}

func lock(dir *os.Root, name string, mode int) (*os.File, error) {
	file, err := dir.OpenFile(name, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Linux scratch budget lock: %w", err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(err, file.Close(), errors.New("invalid Linux scratch budget lock"))
	}
	if err := unix.Flock(int(file.Fd()), mode); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = ErrCapacity
		}
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func hostMemory() (uint64, uint64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, fmt.Errorf("read Linux scratch memory capacity: %w", err)
	}
	var total, available uint64
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 54)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = value * 1024
		case "MemAvailable:":
			available = value * 1024
		}
	}
	if total == 0 || available == 0 {
		return 0, 0, errors.New("scratch memory capacity is unavailable")
	}
	available -= min(available, total/8)
	return cgroupMemory(total, available)
}

func cgroupMemory(total, available uint64) (uint64, uint64, error) {
	membership, err := readCgroupMembership()
	if err != nil {
		return 0, 0, err
	}
	return cgroupMemoryForMembership(membership, total, available, readCgroupMounts)
}

func readCgroupMembership() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read Linux scratch cgroup: %w", err)
	}
	return string(data), nil
}

func readCgroupMounts() (string, error) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	return string(mounts), err
}

func cgroupMemoryForMembership(membership string, total, available uint64, readMounts func() (string, error)) (uint64, uint64, error) {
	path, err := memoryMembershipPath(membership)
	if err != nil {
		return 0, 0, err
	}
	if path == "" {
		return total, available, nil
	}
	result := visitMemoryMount(readMounts, func(root string) error {
		limitedTotal, limitedAvailable, err := hierarchyMemory(root, path, total, available)
		if err == nil {
			total, available = limitedTotal, limitedAvailable
		}
		return err
	})
	if result != nil {
		return 0, 0, result
	}
	return total, available, nil
}

func memoryMembershipPath(membership string) (string, error) {
	var path string
	for line := range strings.Lines(membership) {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			return "", errors.New("invalid Linux scratch cgroup membership")
		}
		if slices.Contains(strings.Split(fields[1], ","), "memory") {
			return "", errors.New("linux scratch memory accounting requires a cgroup v2 memory controller")
		}
		if fields[0] == "0" && fields[1] == "" {
			path = fields[2]
			if !filepath.IsAbs(path) || filepath.Clean(path) != path {
				return "", errors.New("unobservable Linux scratch cgroup membership")
			}
		}
	}
	return path, nil
}

func visitMemoryMount(readMounts func() (string, error), visit func(string) error) error {
	mounts, err := readMounts()
	if err != nil {
		return fmt.Errorf("read Linux scratch cgroup mounts: %w", err)
	}
	resultErr := errors.New("complete Linux scratch cgroup memory hierarchy is unavailable")
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.Lines(mounts) {
		mount, fs, ok := strings.Cut(line, " - ")
		fields := strings.Fields(mount)
		if !ok || !strings.HasPrefix(fs, "cgroup2 ") || len(fields) < 5 || fields[3] != "/" {
			continue
		}
		root := unescape.Replace(fields[4])
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			continue
		}
		if err := visit(root); err == nil {
			return nil
		} else {
			resultErr = errors.Join(resultErr, err)
		}
	}
	return resultErr
}

func hierarchyMemory(root, path string, total, available uint64) (uint64, uint64, error) {
	controllers, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil || !slices.Contains(strings.Fields(string(controllers)), "memory") {
		return 0, 0, errors.Join(errors.New("linux scratch root memory controller is unavailable"), err)
	}
	if _, err := os.Stat(filepath.Join(root, "cgroup.type")); !errors.Is(err, os.ErrNotExist) {
		return 0, 0, errors.Join(errors.New("linux scratch cgroup mount hides ancestor limits"), err)
	}
	if _, err := os.Stat(filepath.Join(root, "memory.max")); !errors.Is(err, os.ErrNotExist) {
		return 0, 0, errors.Join(errors.New("linux scratch cgroup root has unverified ancestors"), err)
	}
	for dir := filepath.Join(root, path); dir != root; dir = filepath.Dir(dir) {
		limit, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			return 0, 0, fmt.Errorf("read Linux scratch cgroup memory limit: %w", err)
		}
		if strings.TrimSpace(string(limit)) == "max" {
			continue
		}
		maximum, limitErr := strconv.ParseUint(strings.TrimSpace(string(limit)), 10, 64)
		current, readErr := os.ReadFile(filepath.Join(dir, "memory.current"))
		used, usedErr := strconv.ParseUint(strings.TrimSpace(string(current)), 10, 64)
		if err := errors.Join(limitErr, readErr, usedErr); err != nil {
			return 0, 0, fmt.Errorf("read Linux scratch cgroup memory usage: %w", err)
		}
		total = min(total, maximum)
		remaining := maximum - min(maximum, used)
		available = min(available, remaining-min(remaining, maximum/8))
	}
	return total, available, nil
}
