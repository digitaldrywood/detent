package landing_test

import (
	"os"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
)

func TestMain(m *testing.M) { os.Exit(testsupport.RunMain(m)) }
func TestNativeExecutionLandingTargetRefusesUnreviewed(t *testing.T) {
	runNativeExecutionLandingTargetRefusesUnreviewed(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
func TestNativeExecutionOperatorLandingTarget(t *testing.T) {
	runNativeExecutionOperatorLandingTarget(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
func TestReviewedItemsUseOneLeaseSlot(t *testing.T) {
	runReviewedItemsUseOneLeaseSlot(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}

func TestNativeLandingScenarios(t *testing.T) {
	scenariotest.RunLandingScenarios(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
func TestLinkedNativeIssueLandsWithoutGitHub(t *testing.T) {
	scenariotest.RunLinkedLandingScenarios(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
