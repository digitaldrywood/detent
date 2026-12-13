package recovery_test

import (
	"os"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
)

func TestMain(m *testing.M) { os.Exit(testsupport.RunMain(m)) }
func TestRunnerHistory(t *testing.T) {
	t.Parallel()
	scenariotest.Run(t, []scenariotest.Scenario{
		{Name: "growing multi-page machine history keeps fresh conflict recovery compact", Rework: true, StaleBase: true, Land: true, WantChanged: true, WantState: "Merging", WantChanges: 1},
	}, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution}, scenariotest.Checks{})
}

func TestNativeRunnerReconnectsRetainedAttempt(t *testing.T) {
	runNativeRunnerReconnectsRetainedAttempt(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}

func TestRunnerReconnection(t *testing.T) {
	t.Parallel()
	scenariotest.Run(t, []scenariotest.Scenario{
		{Name: "same worker reconnects during a provider command and publishes once", Reconnect: true, Staged: true, WantChanged: true, WantState: "In Review", WantChanges: 1},
	}, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution}, scenariotest.Checks{})
}
