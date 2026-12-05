package runner

import (
	"os"
	"testing"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestMain(m *testing.M) {
	if err := testenv.ClearGitEnvironment(); err != nil {
		panic(err)
	}
	for _, key := range []string{
		toolcache.BuildCacheNamespaceEnvironment,
		toolcache.PinScratchRootEnvironment,
		toolcache.PinScratchEnvironment,
		"GOCACHEPROG",
	} {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}
	for key, value := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	goleak.VerifyTestMain(m)
}
