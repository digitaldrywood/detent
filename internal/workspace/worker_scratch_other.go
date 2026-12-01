//go:build !linux

package workspace

import "os/exec"

func ConfigureIsolatedWorkerScratch(*exec.Cmd, string, string) (func() error, error) {
	return func() error { return nil }, nil
}
