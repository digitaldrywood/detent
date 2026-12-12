//go:build !unix

package doctor

import "os"

func openConfinedFileNonBlocking(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}

func isNotDirError(error) bool {
	return false
}
