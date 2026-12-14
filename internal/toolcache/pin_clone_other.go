//go:build !darwin

package toolcache

import "os"

const independentCachePins = false

func cloneCachePin(*os.File, *os.Root, string, int64, []byte) (bool, error) {
	return false, nil
}
