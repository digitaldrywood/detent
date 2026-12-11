//go:build !unix

package workspace

import "io/fs"

func checkoutFileIdentity(fs.FileInfo) string {
	return ""
}
