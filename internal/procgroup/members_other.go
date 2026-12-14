//go:build !darwin && !linux

package procgroup

import "errors"

func LiveGroupSnapshot(map[int]struct{}) (map[int][]GroupMember, error) {
	return nil, errors.New("process group inspection is unsupported")
}
