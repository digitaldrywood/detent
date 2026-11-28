package procgroup

func LiveGroupMembers(group int) ([]GroupMember, error) {
	groups, err := LiveGroupSnapshot(map[int]struct{}{group: {}})
	return groups[group], err
}
