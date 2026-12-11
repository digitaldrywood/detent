//go:build !unix

package gotestreceipt

import "os"

func lockWrapperRootShared(string) func() {
	return func() {}
}

func tryLockWrapperRootExclusive(*os.File) bool {
	return true
}

func removeEmptyDirInRoot(rootRoot *os.Root, _ *os.File, key string) error {
	return rootRoot.Remove(key)
}
