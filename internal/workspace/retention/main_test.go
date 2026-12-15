package retention

import (
	"os"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestMain(m *testing.M) {
	os.Exit(gitfixture.RunTests(m))
}
