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
