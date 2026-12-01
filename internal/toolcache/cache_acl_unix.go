//go:build unix && !darwin

package toolcache

import "errors"

func resetCacheDirectoryACL(int, string) error { return errors.ErrUnsupported }
