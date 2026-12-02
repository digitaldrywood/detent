//go:build !windows

package codexprofile

import "errors"

func createCodexProfileJunction(string, string) error {
	return errors.New("codex directory junctions require Windows")
}
