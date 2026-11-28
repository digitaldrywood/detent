//go:build unix

package procgroup

import (
	"strconv"
	"strings"
)

func LiveGroupMembers(group int) ([]GroupMember, error) {
	members, err := inspectProcessGroup(group)
	if err != nil {
		return nil, err
	}
	var live []GroupMember
	for _, member := range members {
		if strings.HasPrefix(member.state, "Z") {
			continue
		}
		pid, err := strconv.Atoi(member.pid)
		if err != nil {
			return nil, err
		}
		parent, err := strconv.Atoi(member.ppid)
		if err != nil {
			return nil, err
		}
		identity, err := inspectProcess(pid)
		if err != nil {
			return nil, err
		}
		if identity.GroupID == group {
			live = append(live, GroupMember{Identity: identity, ParentPID: parent})
		}
	}
	return live, nil
}
