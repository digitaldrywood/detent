//go:build !unix

package procgroup

import "errors"

func LiveGroupMembers(int) ([]GroupMember, error) {
	return nil, errors.New("process group inspection is unsupported")
}
