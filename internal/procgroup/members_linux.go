package procgroup

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func LiveGroupSnapshot(groups map[int]struct{}) (map[int][]GroupMember, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	boot, err := linuxBootTime()
	if err != nil {
		return nil, err
	}
	result := make(map[int][]GroupMember)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		group, err := syscall.Getpgid(pid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect process group: %w", err)
		}
		if _, ok := groups[group]; !ok {
			continue
		}
		_, fields, err := linuxProcessStat(pid)
		if err != nil {
			return nil, err
		}
		if fields[2] != strconv.Itoa(group) {
			return nil, errors.New("process changed group during snapshot")
		}
		if (fields[0] == "Z" || fields[0] == "X") && fields[17] == "1" {
			continue
		}
		parent, parentErr := strconv.Atoi(fields[1])
		ticks, ticksErr := strconv.ParseInt(fields[19], 10, 64)
		if err := errors.Join(parentErr, ticksErr); err != nil {
			return nil, fmt.Errorf("parse process group member: %w", err)
		}
		result[group] = append(result[group], GroupMember{Identity: Identity{PID: pid, GroupID: group, StartedAt: linuxStartTime(boot, ticks)}, ParentPID: parent})
	}
	return result, nil
}
