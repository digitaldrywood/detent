package runner

import (
	"fmt"
	"os"
	"testing"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/runner/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.ClearGitEnvironment(); err != nil {
		panic(err)
	}
	if err := testenv.ClearManagedGoCacheEnvironment(); err != nil {
		panic(err)
	}
	for key, value := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	defer func() {
		if err := gitfixture.Cleanup(); err != nil {
			fmt.Fprintf(os.Stderr, "cleanup runner gitfixture seeds: %v\n", err)
		}
	}()
	goleak.VerifyTestMain(m)
}
