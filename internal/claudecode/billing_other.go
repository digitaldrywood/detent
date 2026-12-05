//go:build !darwin

package claudecode

import "context"

func readClaudeKeychainToken(_ context.Context, _ string) string {
	return ""
}
