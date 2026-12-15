//go:build !unix && !windows

package retention

import "os"

func checkoutPathIdentity(string) string {
	return ""
}

func CheckoutRootIdentity(*os.Root, string) string {
	return ""
}
