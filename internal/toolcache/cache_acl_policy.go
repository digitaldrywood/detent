//go:build unix

package toolcache

import "errors"

var ErrUnsafeCacheACL = errors.New("project cache path has an unsafe access control entry")

type CacheDirectoryACLPolicy uint8

const (
	CacheACLReadOnly CacheDirectoryACLPolicy = iota
	CacheACLDenyOnly
	CacheACLNone
)

func inactiveCacheACLNeedsReset(path string) (bool, error) {
	err := CheckCacheDirectoryACL(path, CacheACLNone)
	if errors.Is(err, ErrUnsafeCacheACL) {
		return true, nil
	}
	return false, err
}
