package scratchbudget

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func validationMemoryParent(required bool) (parent, mount string, _ error) {
	membership, err := readCgroupMembership()
	if err != nil {
		return "", "", err
	}
	path, err := memoryMembershipPath(membership)
	if err != nil {
		return "", "", err
	}
	if filepath.Base(path) != "detent-runner" {
		if required {
			return "", "", errors.New("validation requires delegated cgroup v2 memory and pids controllers with a detent-runner subgroup")
		}
		return "", "", nil
	}
	err = visitMemoryMount(readCgroupMounts, func(root string) error {
		if _, _, err := hierarchyMemory(root, filepath.Dir(path), 0, 0); err != nil {
			return err
		}
		candidate := filepath.Join(root, filepath.Dir(path))
		controllers := []string{"memory"}
		if required {
			controllers = append(controllers, "pids")
		}
		for _, controller := range controllers {
			if _, err := os.Stat(filepath.Join(root, path, controller+".max")); errors.Is(err, os.ErrNotExist) {
				if err := writeMemoryControl(candidate, "cgroup.subtree_control", "+"+controller); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		parent = candidate
		mount = root
		return nil
	})
	return parent, mount, err
}

func BindValidationMemory(cmd *exec.Cmd, budget uint64) (func() error, error) {
	parent, mount, err := validationMemoryParent(true)
	if err != nil {
		return nil, err
	}
	tasks, err := validationTaskLimit(parent, mount)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "detent-validation-")
	if err != nil {
		return nil, fmt.Errorf("create validation memory cgroup: %w", err)
	}
	for _, control := range []struct{ name, value string }{
		{"memory.max", strconv.FormatUint(budget, 10)}, {"memory.swap.max", "0"}, {"memory.oom.group", "1"},
		{"pids.max", strconv.FormatUint(tasks, 10)},
	} {
		if err := writeMemoryControl(dir, control.name, control.value); err != nil {
			return nil, errors.Join(err, os.Remove(dir))
		}
	}
	kill, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open validation memory cleanup control: %w", err), os.Remove(dir))
	}
	fd, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(err, kill.Close(), os.Remove(dir))
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(fd.Fd())
	return func() error {
		_, err := kill.WriteString("1")
		closeErr := errors.Join(kill.Close(), fd.Close())
		return errors.Join(err, closeErr, removeValidationCgroup(os.Remove, dir, time.Sleep))
	}, nil
}

const (
	validationCgroupRemoveAttempts = 200
	validationCgroupRemoveInterval = 10 * time.Millisecond
)

func removeValidationCgroup(remove func(string) error, dir string, sleep func(time.Duration)) error {
	for attempt := range validationCgroupRemoveAttempts {
		err := remove(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) || attempt == validationCgroupRemoveAttempts-1 {
			return err
		}
		sleep(validationCgroupRemoveInterval)
	}
	return nil
}

func validationTaskLimit(parent, root string) (uint64, error) {
	limit := uint64(1024)
	for dir := parent; dir != root; dir = filepath.Dir(dir) {
		if filepath.Dir(dir) == dir {
			return 0, errors.New("validation cgroup is outside its mount")
		}
		raw, err := os.ReadFile(filepath.Join(dir, "pids.max"))
		if err != nil {
			return 0, fmt.Errorf("read validation ancestor task limit: %w", err)
		}
		value := strings.TrimSpace(string(raw))
		if value != "max" {
			tasks, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return 0, errors.New("invalid validation ancestor task limit")
			}
			limit = min(limit, tasks/(2*slotsPerClass))
		}
	}
	if limit < 8 {
		return 0, errors.New("insufficient validation cgroup task capacity")
	}
	return limit, nil
}

func writeMemoryControl(dir, name, value string) error {
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open validation cgroup control: %w", err)
	}
	_, err = file.WriteString(value)
	return errors.Join(err, file.Close())
}
