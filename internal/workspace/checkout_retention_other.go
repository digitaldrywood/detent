//go:build !unix && !windows

package workspace

import "os"

func checkoutPathIdentity(string) string {
	return ""
}

func checkoutRootIdentity(*os.Root, string) string {
	return ""
}
