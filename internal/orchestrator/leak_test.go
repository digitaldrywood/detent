package orchestrator

import (
	"flag"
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
	if err := flag.Set("test.parallel", "8"); err != nil {
		panic(err)
	}
	goleak.VerifyTestMain(m)
}
