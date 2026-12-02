//go:build !windows

package landing

import "testing"

func TestLandingRemovalGitFailure(t *testing.T) {
	testLandingRemovalFailure(t, []string{"git removal fails"})
}
