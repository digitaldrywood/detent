package procgroup

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

func LiveGroupSnapshot(groups map[int]struct{}) (map[int][]GroupMember, error) {
	table, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("inspect process group snapshot: %w", err)
	}
	result := make(map[int][]GroupMember)
	for _, info := range table {
		group := int(info.Eproc.Pgid)
		if _, ok := groups[group]; !ok || darwinProcessExited(info.Proc.P_stat, info.Proc.P_flag) {
			continue
		}
		start := info.Proc.P_starttime
		identity := Identity{PID: int(info.Proc.P_pid), GroupID: group, StartedAt: time.Unix(start.Sec, int64(start.Usec)*int64(time.Microsecond)).UTC()}
		result[group] = append(result[group], GroupMember{Identity: identity, ParentPID: int(info.Eproc.Ppid)})
	}
	return result, nil
}
