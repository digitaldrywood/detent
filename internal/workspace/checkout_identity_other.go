//go:build !unix && !windows

package workspace

import (
	"io/fs"
	"os"
)

func checkoutDirIdentity(string) (string, error) {
	return "", nil
}

func checkoutDirIdentityFromRoot(*os.Root, string, fs.FileInfo) (string, error) {
	return "", nil
}

func pinCheckoutDirForGitRemove(*os.Root, string, fs.FileInfo) (func() error, error) {
	return func() error { return nil }, nil
}
