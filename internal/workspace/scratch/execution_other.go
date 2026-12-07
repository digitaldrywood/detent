//go:build !unix

package scratch

import "github.com/digitaldrywood/detent/internal/isolation"

func PrepareExecutionRoot(func(string) (string, error)) (string, error) {
	return "", isolation.ErrSandboxUnavailable
}

func ExistingExecutionRoot(func(string) (string, error)) (string, error) {
	return "", isolation.ErrSandboxUnavailable
}
