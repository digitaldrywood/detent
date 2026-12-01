//go:build !unix

package workspace

import "github.com/digitaldrywood/detent/internal/isolation"

func PrepareExecutionScratchRoot() (string, error) {
	return "", isolation.ErrSandboxUnavailable
}

func ExistingExecutionScratchRoot() (string, error) {
	return "", isolation.ErrSandboxUnavailable
}
