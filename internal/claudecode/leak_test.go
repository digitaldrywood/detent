package claudecode

import (
	"os"
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	_ = os.Unsetenv("CLAUDE_CODE_OAUTH_TOKEN")
	goleak.VerifyTestMain(m)
}
